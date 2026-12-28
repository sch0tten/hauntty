package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// testGuest is a hypervisor with one running guest whose agent answers, and
// a connection to it.
func testGuest(t *testing.T) (*virtConn, libvirt.Domain, *fakeAgent) {
	t.Helper()
	h := newFakeHypervisor(t)
	g := h.addGuest("web01")
	return h.conn(), g.dom, g.agent
}

// payload is n bytes that no two offsets share a run of, so that a chunk
// written twice, dropped or reordered changes the file.
func payload(n int) []byte {
	out := make([]byte, 0, n+sha256.Size)
	var block [sha256.Size]byte
	for i := 0; len(out) < n; i++ {
		block = sha256.Sum256(append(block[:], byte(i), byte(i>>8)))
		out = append(out, block[:]...)
	}
	return out[:n]
}

// What an agent honours is read from the agent, per command, and an agent
// that cannot be read is not assumed to honour anything.
func TestAgentProbeReadsWhatTheAgentHonours(t *testing.T) {
	t.Run("everything enabled", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		ga := agentProbe(c.l, dom)
		if !ga.Present || !ga.Exec || !ga.FileIO || ga.Version != fakeAgentVersion || ga.Hostname != "web01" || ga.Arch == "" {
			t.Errorf("probe = %+v", ga)
		}
		agent.requireSafe(t)
	})
	t.Run("an image that blocks exec and file commands", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.disable(fakeRHELBlocked...)
		ga := agentProbe(c.l, dom)
		if !ga.Present || ga.Exec || ga.FileIO || !strings.Contains(ga.Detail, "both disabled") {
			t.Errorf("probe = %+v", ga)
		}
		if n := agent.count("guest-exec"); n != 0 {
			t.Errorf("guest-exec was tried %d time(s) on an agent that says it is disabled", n)
		}
	})
	t.Run("exec blocked, files allowed", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.disable("guest-exec")
		if ga := agentProbe(c.l, dom); !ga.Present || ga.Exec || !ga.FileIO || !strings.Contains(ga.Detail, "guest-exec is disabled") {
			t.Errorf("probe = %+v", ga)
		}
	})
	t.Run("status blocked means exec is unusable", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.disable("guest-exec-status")
		if ga := agentProbe(c.l, dom); ga.Exec {
			t.Errorf("exec reported usable without guest-exec-status: %+v", ga)
		}
	})
	t.Run("a guest-info reply that is not JSON", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.replies["guest-info"] = `{"return": {"version": "8.2.2", "supported_commands": [`
		if ga := agentProbe(c.l, dom); !ga.Present || ga.Exec || ga.FileIO {
			t.Errorf("an unreadable gate must enable nothing: %+v", ga)
		}
	})
	t.Run("agent not connected", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.connected = false
		if ga := agentProbe(c.l, dom); ga.Present || !strings.Contains(ga.Detail, "not answering") {
			t.Errorf("probe = %+v", ga)
		}
	})
	t.Run("no agent channel", func(t *testing.T) {
		h := newFakeHypervisor(t)
		g := h.addGuest("web01")
		g.channel = false
		if ga := agentProbe(h.conn().l, g.dom); ga.Present || !strings.Contains(ga.Detail, "no guest-agent channel") {
			t.Errorf("probe = %+v", ga)
		}
	})
	t.Run("domain not running", func(t *testing.T) {
		h := newFakeHypervisor(t)
		g := h.addGuest("web01")
		g.state = libvirt.DomainShutoff
		if ga := agentProbe(h.conn().l, g.dom); ga.Present || !strings.Contains(ga.Detail, "not running") {
			t.Errorf("probe = %+v", ga)
		}
	})
}

// A command's exit status and its two streams come back as the guest
// produced them.
func TestAgentExec(t *testing.T) {
	c, dom, agent := testGuest(t)
	out, errOut, rc, truncated, err := agentSh(c.l, dom, `echo to-stdout; echo to-stderr >&2; exit 7`, 10*time.Second)
	if err != nil || out != "to-stdout\n" || errOut != "to-stderr\n" || rc != 7 || truncated {
		t.Errorf("out=%q err=%q rc=%d truncated=%v error=%v", out, errOut, rc, truncated, err)
	}
	// Killed by a signal: the shell's convention, 128 + the signal.
	if _, _, rc, _, err := agentSh(c.l, dom, `kill -TERM $$`, 10*time.Second); err != nil || rc != 128+15 {
		t.Errorf("a command killed by SIGTERM: rc=%d error=%v", rc, err)
	}
	// Text outside ASCII reaches the guest unchanged, and comes back so.
	if out, _, _, _, err := agentSh(c.l, dom, `printf '%s' 'café ☕ 𝄞'`, 10*time.Second); err != nil || out != "café ☕ 𝄞" {
		t.Errorf("non-ASCII round trip: %q (%v)", out, err)
	}
	// What the script names in the guest is in the guest.
	if _, _, rc, _, err := agentSh(c.l, dom, `echo here > /srv/marker`, 10*time.Second); err != nil || rc != 0 {
		t.Fatalf("rc=%d err=%v", rc, err)
	}
	if b, err := os.ReadFile(agent.hostPath("/srv/marker")); err != nil || string(b) != "here\n" {
		t.Errorf("the guest's /srv/marker: %q (%v)", b, err)
	}
	agent.requireSafe(t)
}

// A command that does not finish is an error after its deadline, with every
// status poll bounded on its own: never a caller that waits on the guest.
func TestAgentExecGivesUpAtItsDeadline(t *testing.T) {
	c, dom, agent := testGuest(t)
	agent.script = func(string) (string, string, int, bool) { return "", "", execNeverExits, true }
	start := time.Now()
	_, _, rc, _, err := agentSh(c.l, dom, "sleep 600", 150*time.Millisecond)
	if err == nil || rc != -1 || !strings.Contains(err.Error(), "did not finish within") {
		t.Errorf("rc=%d err=%v", rc, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("gave up after %s, the deadline was 150ms", took)
	}
	if agent.count("guest-exec-status") < 2 {
		t.Errorf("the command was polled %d time(s)", agent.count("guest-exec-status"))
	}
	agent.requireSafe(t)
}

// What the agent or libvirt could not deliver whole is said, never passed on
// as the command's output.
func TestAgentExecReportsWhatDidNotComeBackWhole(t *testing.T) {
	t.Parallel()
	t.Run("the agent's capture limit", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.captureCap = 1000
		out, _, rc, truncated, err := agentSh(c.l, dom, `head -c 5000 /dev/zero | tr '\0' x`, 10*time.Second)
		if err != nil || rc != 0 || !truncated || len(out) != 1000 {
			t.Errorf("len(out)=%d rc=%d truncated=%v err=%v", len(out), rc, truncated, err)
		}
	})
	t.Run("stderr alone truncated", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.captureCap = 1000
		if _, _, _, truncated, err := agentSh(c.l, dom, `head -c 5000 /dev/zero | tr '\0' x >&2`, 10*time.Second); err != nil || !truncated {
			t.Errorf("truncated=%v err=%v", truncated, err)
		}
	})
	t.Run("the bound is within what libvirt carries", func(t *testing.T) {
		c, dom, _ := testGuest(t)
		out, _, _, truncated, err := agentSh(c.l, dom, fmt.Sprintf(`head -c %d /dev/zero | tr '\0' x`, protocol.MaxGuestReply), 20*time.Second)
		if err != nil || truncated || len(out) != protocol.MaxGuestReply {
			t.Errorf("len(out)=%d truncated=%v err=%v", len(out), truncated, err)
		}
	})
	t.Run("more than libvirt will encode", func(t *testing.T) {
		c, dom, _ := testGuest(t)
		_, _, rc, _, err := agentSh(c.l, dom, fmt.Sprintf(`head -c %d /dev/zero | tr '\0' x`, 4<<20), 20*time.Second)
		if err == nil || rc != -1 || !strings.Contains(err.Error(), "hauntty guest pull") {
			t.Errorf("rc=%d err=%v", rc, err)
		}
	})
	t.Run("output that is not base64", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.replies["guest-exec-status"] = `{"return": {"exited": true, "exitcode": 0, "out-data": "%%%not base64%%%"}}`
		if out, _, rc, _, err := agentSh(c.l, dom, "true", time.Second); err == nil || rc != -1 || out != "" {
			t.Errorf("an undecodable reply was passed on as output: out=%q rc=%d err=%v", out, rc, err)
		}
	})
	t.Run("a status reply that is not JSON", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.replies["guest-exec-status"] = `{"return": {"exited": tr`
		if _, _, rc, _, err := agentSh(c.l, dom, "true", time.Second); err == nil || rc != -1 {
			t.Errorf("rc=%d err=%v", rc, err)
		}
	})
	t.Run("no pid", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.replies["guest-exec"] = `{"return": {}}`
		if _, _, rc, _, err := agentSh(c.l, dom, "true", time.Second); err == nil || rc != -1 {
			t.Errorf("rc=%d err=%v", rc, err)
		}
		if agent.count("guest-exec-status") != 0 {
			t.Error("a status was asked for a command that was never started")
		}
	})
	t.Run("exec blocked by the image", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.disable("guest-exec")
		if _, _, rc, _, err := agentSh(c.l, dom, "true", time.Second); err == nil || rc != -1 || !strings.Contains(err.Error(), "has been disabled") {
			t.Errorf("rc=%d err=%v", rc, err)
		}
	})
}

// A file larger than several chunks arrives byte for byte, and no single
// guest-file-write carries more than GuestFileChunk: above twice that the
// agent stops answering for good, and the fake does the same (it fails the
// test when it is wedged).
func TestAgentWriteFileSendsBoundedChunks(t *testing.T) {
	for _, size := range []int{0, 1, protocol.GuestFileChunk - 1, protocol.GuestFileChunk, protocol.GuestFileChunk + 1, 3*protocol.GuestFileChunk + 4321, 8 * protocol.GuestFileChunk} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			c, dom, agent := testGuest(t)
			data := payload(size)
			if err := agentWriteFile(c.l, dom, "/srv/blob", data); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(agent.hostPath("/srv/blob"))
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("the guest holds %d bytes (%v), sent %d; identical=%v", len(got), err, len(data), bytes.Equal(got, data))
			}
			if agent.largestData > protocol.GuestFileChunk {
				t.Errorf("one guest-file-write carried %d bytes, above GuestFileChunk (%d)", agent.largestData, protocol.GuestFileChunk)
			}
			want := (size + protocol.GuestFileChunk - 1) / protocol.GuestFileChunk
			if n := agent.count("guest-file-write"); n != want {
				t.Errorf("%d writes for %d bytes, want %d", n, size, want)
			}
			if agent.openHandles() != 0 {
				t.Error("the file handle was left open in the guest")
			}
			agent.requireSafe(t)
		})
	}
	if 2*protocol.GuestFileChunk > fakeWedgeAbove {
		t.Errorf("GuestFileChunk is %d: it has to stay at half of the %d bytes the agent is known to accept", protocol.GuestFileChunk, fakeWedgeAbove)
	}
}

// A write the guest did not take whole is an error, and the handle is not
// left open behind it.
func TestAgentWriteFileFailures(t *testing.T) {
	t.Run("a short write", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.replies["guest-file-write"] = `{"return": {"count": 10, "eof": false}}`
		err := agentWriteFile(c.l, dom, "/srv/blob", payload(100))
		if err == nil || !strings.Contains(err.Error(), "short write") {
			t.Errorf("err=%v", err)
		}
		if agent.openHandles() != 0 {
			t.Error("the handle was left open after a failed write")
		}
	})
	t.Run("a directory that does not exist", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		err := agentWriteFile(c.l, dom, "/srv/missing/blob", payload(100))
		if err == nil || !strings.Contains(err.Error(), "/srv/missing/blob") {
			t.Errorf("err=%v", err)
		}
		if agent.count("guest-file-write") != 0 {
			t.Error("bytes were sent to a file that could not be opened")
		}
	})
	t.Run("an open reply that is not a handle", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.replies["guest-file-open"] = `{"return": "seven"}`
		if err := agentWriteFile(c.l, dom, "/srv/blob", payload(100)); err == nil {
			t.Error("accepted")
		}
		if agent.count("guest-file-write") != 0 {
			t.Error("bytes were sent without a handle")
		}
	})
	t.Run("file commands blocked by the image", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.disable(fakeRHELBlocked...)
		if err := agentWriteFile(c.l, dom, "/srv/blob", payload(100)); err == nil || !strings.Contains(err.Error(), "has been disabled") {
			t.Errorf("err=%v", err)
		}
	})
}

// A file is read out whole in bounded reads, including one whose size is a
// multiple of the read (the agent says "end of file" on the read after).
func TestAgentReadFile(t *testing.T) {
	for _, size := range []int{0, 1, protocol.GuestFileChunk, 2 * protocol.GuestFileChunk, 3*protocol.GuestFileChunk + 99} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			c, dom, agent := testGuest(t)
			data := payload(size)
			if err := os.WriteFile(agent.hostPath("/srv/blob"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := agentReadFile(c.l, dom, "/srv/blob", protocol.MaxTransferBytes)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("read %d bytes (%v), the file has %d; identical=%v", len(got), err, len(data), bytes.Equal(got, data))
			}
			if agent.largestRead > protocol.GuestFileChunk {
				t.Errorf("one guest-file-read asked for %d bytes, above GuestFileChunk (%d)", agent.largestRead, protocol.GuestFileChunk)
			}
			if agent.openHandles() != 0 {
				t.Error("the file handle was left open in the guest")
			}
			agent.requireSafe(t)
		})
	}
}

// The cap is on what the daemon holds, and a reply written inside the guest
// cannot talk the loop into running on.
func TestAgentReadFileIsBounded(t *testing.T) {
	// A guest with a file in it, for the cases where the reply is what is
	// wrong and not the file.
	withFile := func(t *testing.T) (*virtConn, libvirt.Domain, *fakeAgent) {
		c, dom, agent := testGuest(t)
		if err := os.WriteFile(agent.hostPath("/srv/blob"), payload(10), 0o600); err != nil {
			t.Fatal(err)
		}
		return c, dom, agent
	}
	t.Run("a file one byte over the cap", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		const max = 3*protocol.GuestFileChunk + 10
		if err := os.WriteFile(agent.hostPath("/srv/blob"), payload(max+1), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := agentReadFile(c.l, dom, "/srv/blob", max)
		if err == nil || got != nil || !strings.Contains(err.Error(), "transfer cap") {
			t.Errorf("got %d bytes, err=%v", len(got), err)
		}
		if n := agent.count("guest-file-read"); n > 4 {
			t.Errorf("%d reads of a file refused at %d bytes: the cap is checked as the bytes arrive", n, max)
		}
		if agent.openHandles() != 0 {
			t.Error("the handle was left open after a refused read")
		}
	})
	t.Run("a file exactly at the cap", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		const max = 2 * protocol.GuestFileChunk
		if err := os.WriteFile(agent.hostPath("/srv/blob"), payload(max), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := agentReadFile(c.l, dom, "/srv/blob", max); err != nil || len(got) != max {
			t.Errorf("got %d bytes, err=%v", len(got), err)
		}
	})
	t.Run("a reply that claims bytes it does not carry", func(t *testing.T) {
		c, dom, agent := withFile(t)
		agent.replies["guest-file-read"] = `{"return": {"count": 4096, "buf-b64": "", "eof": false}}`
		done := make(chan error, 1)
		go func() {
			_, err := agentReadFile(c.l, dom, "/srv/blob", protocol.MaxTransferBytes)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Error("accepted")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the read loops for as long as the guest keeps answering")
		}
		if n := agent.count("guest-file-read"); n != 1 {
			t.Errorf("%d reads, want the one that showed the reply to be wrong", n)
		}
	})
	t.Run("an empty read without the end-of-file flag", func(t *testing.T) {
		c, dom, agent := withFile(t)
		agent.replies["guest-file-read"] = `{"return": {"count": 0, "buf-b64": "", "eof": false}}`
		if got, err := agentReadFile(c.l, dom, "/srv/blob", protocol.MaxTransferBytes); err != nil || len(got) != 0 {
			t.Errorf("got %d bytes, err=%v", len(got), err)
		}
	})
	t.Run("a payload that is not base64", func(t *testing.T) {
		c, dom, agent := withFile(t)
		agent.replies["guest-file-read"] = `{"return": {"count": 3, "buf-b64": "!!!", "eof": true}}`
		if _, err := agentReadFile(c.l, dom, "/srv/blob", protocol.MaxTransferBytes); err == nil {
			t.Error("accepted")
		}
	})
	t.Run("a file that is not there", func(t *testing.T) {
		c, dom, _ := testGuest(t)
		if _, err := agentReadFile(c.l, dom, "/srv/absent", protocol.MaxTransferBytes); err == nil || !strings.Contains(err.Error(), "/srv/absent") {
			t.Errorf("err=%v", err)
		}
	})
}

// Every command of every operation carries a positive number of seconds as
// its deadline: the fake fails the test on any other value. A census pays
// its deadline once per guest that does not answer, so its bound is the
// tighter one.
func TestEveryAgentCallCarriesABoundedDeadline(t *testing.T) {
	t.Parallel()
	c, dom, agent := testGuest(t)
	agentProbe(c.l, dom)
	agentProbeQuick(c.l, dom, censusAgentTimeoutS)
	c.agentIPs(dom)
	if _, _, _, _, err := agentSh(c.l, dom, "true", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := agentWriteFile(c.l, dom, "/srv/blob", payload(protocol.GuestFileChunk+1)); err != nil {
		t.Fatal(err)
	}
	if _, err := agentReadFile(c.l, dom, "/srv/blob", protocol.MaxTransferBytes); err != nil {
		t.Fatal(err)
	}
	self := &selfBinary{data: []byte("#!/bin/sh\necho a build\n")}
	self.sum = hashBytes(self.data)
	if _, err := guestDeploy(c, dom, "web01", "", self); err != nil {
		t.Fatal(err)
	}
	findGuestHauntty(c.l, dom, self.sum)
	agent.requireSafe(t)

	seen := map[string]bool{}
	for _, call := range agent.calls {
		seen[call.name] = true
		if call.timeout < 1 || call.timeout > agentTimeoutS {
			t.Errorf("%s carried timeout %d, want 1..%d seconds", call.name, call.timeout, agentTimeoutS)
		}
	}
	for _, name := range []string{"guest-ping", "guest-info", "guest-exec", "guest-exec-status", "guest-file-open", "guest-file-write", "guest-file-read", "guest-file-close", "guest-network-get-interfaces"} {
		if !seen[name] {
			t.Errorf("%s was never sent: this test no longer covers it", name)
		}
	}
	if censusAgentTimeoutS > agentTimeoutS {
		t.Errorf("censusAgentTimeoutS (%d) exceeds agentTimeoutS (%d)", censusAgentTimeoutS, agentTimeoutS)
	}
}

// An agent that has stopped answering costs each call its own deadline and
// is then an error that says what to look at; nothing waits on it.
func TestAnAgentThatStoppedAnsweringIsAnErrorNotAHang(t *testing.T) {
	c, dom, agent := testGuest(t)
	if err := os.WriteFile(agent.hostPath("/srv/blob"), payload(10), 0o600); err != nil {
		t.Fatal(err)
	}
	agent.stopAnswering()
	start := time.Now()

	if ga := agentProbeQuick(c.l, dom, censusAgentTimeoutS); ga.Present || !strings.Contains(ga.Detail, "not answering") {
		t.Errorf("probe = %+v", ga)
	}
	if got := agent.waitedS; got != censusAgentTimeoutS {
		t.Errorf("a census probe of a silent agent waited %ds, want one deadline of %ds", got, censusAgentTimeoutS)
	}
	if _, _, rc, _, err := agentSh(c.l, dom, "true", 10*time.Minute); err == nil || rc != -1 || !strings.Contains(err.Error(), "not answering") {
		t.Errorf("exec: rc=%d err=%v", rc, err)
	}
	if err := agentWriteFile(c.l, dom, "/srv/new", payload(10)); err == nil {
		t.Error("write: accepted")
	}
	if _, err := agentReadFile(c.l, dom, "/srv/blob", protocol.MaxTransferBytes); err == nil {
		t.Error("read: accepted")
	}
	if ips := c.agentIPs(dom); ips != nil {
		t.Errorf("addresses from a silent agent: %v", ips)
	}
	if _, err := guestDeploy(c, dom, "web01", "", &selfBinary{data: []byte("x"), sum: hashBytes([]byte("x"))}); !isAgentUnusable(err) {
		t.Errorf("deploy: %v, want the guest reported out of reach", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the calls took %s of real time", took)
	}
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.unbounded) != 0 {
		t.Errorf("sent without a deadline: %v", agent.unbounded)
	}
	if _, err := os.Stat(agent.hostPath("/srv/new")); err == nil {
		t.Error("a file appeared in a guest whose agent does not answer")
	}
}

// deployBuild is a build to deploy: a script, so that the guest can run it.
func deployBuild(body string) *selfBinary {
	data := []byte("#!/bin/sh\n" + body + "\n")
	return &selfBinary{data: data, sum: hashBytes(data)}
}

// Deploy places the build once: a guest that already holds it is not written
// to, and a guest that holds another build gets this one.
func TestGuestDeployIsIdempotentAndGuardedByDigest(t *testing.T) {
	t.Parallel()
	c, dom, agent := testGuest(t)
	build := deployBuild("echo build one")
	dest := agent.hostPath(defaultGuestDest)

	res, err := guestDeploy(c, dom, "web01", "", build)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Deployed || res.File == nil || res.File.Path != defaultGuestDest || res.File.SHA256 != build.sum || res.File.Mode != 0o755 {
		t.Errorf("first deploy: %+v file=%+v", res, res.File)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, build.data) {
		t.Fatalf("the guest holds %q (%v)", got, err)
	}
	if st, _ := os.Stat(dest); st.Mode().Perm() != 0o755 {
		t.Errorf("mode %v, want 0755", st.Mode().Perm())
	}
	if extra := leftovers(t, filepath.Dir(dest), filepath.Base(dest)); len(extra) != 0 {
		t.Errorf("left beside the destination: %v", extra)
	}
	// The write went to a file mktemp made, and was renamed into place.
	var opened []string
	for _, call := range agent.calls {
		if call.name == "guest-file-open" {
			var in struct{ Path, Mode string }
			json.Unmarshal(call.args, &in)
			opened = append(opened, in.Mode+" "+in.Path)
		}
	}
	if len(opened) != 1 || !strings.HasPrefix(opened[0], "wb /tmp/"+guestTempName) {
		t.Errorf("files opened in the guest: %v, want one mktemp file beside the destination", opened)
	}

	writes, opens := agent.count("guest-file-write"), agent.count("guest-file-open")
	res, err = guestDeploy(c, dom, "web01", "", build)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deployed || !strings.Contains(res.Note, "already current") {
		t.Errorf("second deploy: %+v", res)
	}
	if agent.count("guest-file-write") != writes || agent.count("guest-file-open") != opens {
		t.Error("a guest that already holds this build was written to")
	}

	next := deployBuild("echo build two")
	if res, err = guestDeploy(c, dom, "web01", "", next); err != nil || !res.Deployed {
		t.Fatalf("another build: %+v %v", res, err)
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, next.data) {
		t.Errorf("the guest still holds %q", got)
	}
	agent.requireSafe(t)
}

// A deploy that cannot be right is refused before a byte is written, and one
// whose bytes did not arrive as sent is an error.
func TestGuestDeployRefusals(t *testing.T) {
	t.Parallel()
	build := deployBuild("echo a build")
	wrote := func(agent *fakeAgent) bool {
		return agent.count("guest-file-open") != 0 || agent.count("guest-file-write") != 0
	}
	t.Run("another architecture", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.setArch(otherArch())
		_, err := guestDeploy(c, dom, "web01", "", build)
		if err == nil || !strings.Contains(err.Error(), otherArch()) || wrote(agent) {
			t.Errorf("err=%v wrote=%v", err, wrote(agent))
		}
	})
	t.Run("file commands blocked", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.disable("guest-file-open", "guest-file-write", "guest-file-close")
		if _, err := guestDeploy(c, dom, "web01", "", build); !isAgentUnusable(err) || wrote(agent) {
			t.Errorf("err=%v wrote=%v", err, wrote(agent))
		}
	})
	t.Run("exec blocked", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.disable("guest-exec")
		if _, err := guestDeploy(c, dom, "web01", "", build); !isAgentUnusable(err) || wrote(agent) {
			t.Errorf("err=%v wrote=%v", err, wrote(agent))
		}
	})
	t.Run("this daemon's binary could not be read", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		unreadable := errors.New("the binary is not this account's")
		if _, err := guestDeploy(c, dom, "web01", "", &selfBinary{err: unreadable}); !errors.Is(err, unreadable) || wrote(agent) {
			t.Errorf("err=%v wrote=%v", err, wrote(agent))
		}
	})
	for name, answer := range map[string]string{
		"a mktemp answer that is another path":     "/etc/cron.d/job\n",
		"a mktemp answer beside another directory": "/srv/.hauntty-new.abcdef\n",
		"a mktemp answer with a second line":       "/tmp/.hauntty-new.abcdef\n/etc/passwd\n",
		"a mktemp answer that walks up":            "/tmp/.hauntty-new.abc/../../etc/x\n",
	} {
		t.Run(name, func(t *testing.T) {
			c, dom, agent := testGuest(t)
			agent.script = func(script string) (string, string, int, bool) {
				if strings.Contains(script, "mktemp "+shellQuote(guestTempTemplate(defaultGuestDest))) {
					return answer, "", 0, true
				}
				return "", "", 0, false
			}
			_, err := guestDeploy(c, dom, "web01", "", build)
			if err == nil || !strings.Contains(err.Error(), "mktemp answered") || wrote(agent) {
				t.Errorf("err=%v wrote=%v", err, wrote(agent))
			}
		})
	}
	t.Run("bytes that arrived changed", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.corrupt = true
		_, err := guestDeploy(c, dom, "web01", "", build)
		if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
			t.Errorf("err=%v", err)
		}
	})
}

// A hauntty in a guest is found by the trust rule's own script, run over the
// agent: this build is told from another, and a file that is neither this
// build nor root's is reported and never run.
func TestFindGuestHaunttyOverTheAgent(t *testing.T) {
	t.Parallel()
	c, dom, agent := testGuest(t)
	build := deployBuild(`[ "$1" = version ] && echo "hauntty v0.0.1 (test build)"`)
	if bin := findGuestHauntty(c.l, dom, build.sum); bin != nil {
		t.Fatalf("found %+v in an empty guest", bin)
	}
	if _, err := guestDeploy(c, dom, "web01", "", build); err != nil {
		t.Fatal(err)
	}
	bin := findGuestHauntty(c.l, dom, build.sum)
	if bin == nil || bin.Path != defaultGuestDest || !bin.Current || bin.Trust != protocol.TrustDigest || bin.SHA256 != build.sum || bin.Version != "hauntty v0.0.1 (test build)" || bin.VersionNote != "" {
		t.Fatalf("found %+v", bin)
	}

	// Another file at the path `connect` uses, executable, not this build
	// and not root's: reported untrusted, and its version is never asked,
	// because asking would run it as root.
	marker := agent.hostPath("/srv/ran")
	planted := "#!/bin/sh\ntouch " + shellQuote(marker) + "\necho planted\n"
	if err := os.WriteFile(agent.hostPath(defaultGuestDest), []byte(planted), 0o755); err != nil {
		t.Fatal(err)
	}
	execs := agent.count("guest-exec")
	bin = findGuestHauntty(c.l, dom, build.sum)
	if bin == nil || bin.Trust != protocol.TrustUntrusted || bin.Current || bin.Version != "" || bin.VersionNote != "" {
		t.Errorf("a planted file: %+v", bin)
	}
	if n := agent.count("guest-exec") - execs; n != 1 {
		t.Errorf("%d commands sent for an untrusted candidate, want the one that classified it", n)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the planted file was executed")
	}
	agent.requireSafe(t)
}

// A trusted binary whose version could not be read is still reported by
// its digest and trust, and says that its version was not read and why: an
// empty version alone reads as an answer.
func TestGuestVersionThatWasNotReadIsSaid(t *testing.T) {
	t.Parallel()
	build := deployBuild(`[ "$1" = version ] && echo "hauntty v0.0.1 (test build)"`)
	isVersionCommand := func(script string) bool {
		return strings.Contains(script, "__ht_run ") && strings.HasSuffix(script, " version 2>&1")
	}
	for name, tc := range map[string]struct {
		out  string
		rc   int
		want string
	}{
		"refused at run time": {"hauntty: /tmp/hauntty-agent changed since it was checked (or is not a bounded regular file)\n", 125,
			"version not read: `hauntty version` exited 125: hauntty: /tmp/hauntty-agent changed since it was checked"},
		"failed without a word": {"", 1, "version not read: `hauntty version` exited 1"},
		"printed nothing":       {"\n", 0, "version not read: `hauntty version` printed nothing"},
	} {
		t.Run(name, func(t *testing.T) {
			c, dom, agent := testGuest(t)
			if _, err := guestDeploy(c, dom, "web01", "", build); err != nil {
				t.Fatal(err)
			}
			asked := false
			agent.script = func(script string) (string, string, int, bool) {
				if isVersionCommand(script) {
					asked = true
					return tc.out, "", tc.rc, true
				}
				return "", "", 0, false
			}
			bin := findGuestHauntty(c.l, dom, build.sum)
			if !asked {
				t.Fatal("the version was never asked")
			}
			if bin == nil || bin.Trust != protocol.TrustDigest || !bin.Current || bin.SHA256 != build.sum || bin.Version != "" || !strings.HasPrefix(bin.VersionNote, tc.want) {
				t.Errorf("found %+v, want a version note starting %q", bin, tc.want)
			}
		})
	}
	t.Run("the agent did not run it", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.disable("guest-exec")
		bin := withGuestVersion(c.l, dom, &protocol.GuestBin{Path: defaultGuestDest, SHA256: build.sum, Trust: protocol.TrustDigest, Current: true}, build.sum)
		if bin.Version != "" || !strings.HasPrefix(bin.VersionNote, "version not read: ") || !strings.Contains(bin.VersionNote, "disabled") {
			t.Errorf("%+v", bin)
		}
	})
}

func TestTranslateAgentError(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
		code string // the error_code a client gets
		not  string // what the message must not say
	}{
		{
			// The command ran fine in the guest; only its OUTPUT could not come
			// back. Without naming a next step this reads as a broken guest and
			// sends the operator looking in the wrong place.
			name: "reply too large to encode",
			in:   "internal error: unable to encode message payload",
			want: []string{"head/tail/grep", "hauntty guest pull", strconv.Itoa(protocol.MaxGuestReply), "message limit"},
			code: protocol.ErrGuestReplyTooLarge,
		},
		{
			// libvirt's agent buffer overflowed: the channel is gone on the
			// hypervisor's side, and the guest is not where to look.
			name: "reply past libvirt's agent buffer",
			in:   "No complete agent response found in 10485760 bytes: Numerical result out of range",
			want: []string{"agent buffer", "libvirtd", "reboot the guest", "restart qemu-guest-agent"},
			code: protocol.ErrGuestChannelBroken,
			not:  "check `systemctl status",
		},
		{
			name: "channel held broken by libvirt",
			in:   "Guest agent is not responding: QEMU guest agent is not available due to an error",
			want: []string{"hypervisor's side", "may be fine", "libvirtd", "reboot the guest"},
			code: protocol.ErrGuestChannelBroken,
			not:  "check `systemctl status",
		},
		{
			name: "domain has no agent channel",
			in:   "internal error: unable to execute QEMU agent command: Guest agent is not configured",
			want: []string{"org.qemu.guest_agent.0", "qemu-guest-agent"},
			code: protocol.ErrGuestAgentUnavailable,
		},
		{
			name: "channel exists, agent silent",
			in:   "Guest agent is not connected",
			want: []string{"systemctl status qemu-guest-agent"},
			code: protocol.ErrGuestAgentUnavailable,
		},
		{
			name: "agent stopped answering",
			in:   "Guest agent is not responding: QEMU guest agent is not connected",
			want: []string{"systemctl status qemu-guest-agent"},
			code: protocol.ErrGuestAgentUnavailable,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := translateAgentError(errors.New(c.in)).Error()
			if got == c.in {
				t.Fatalf("error passed through untranslated: %s", got)
			}
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("message never names %q, so the reader is not told what to do next: %s", w, got)
				}
			}
			if c.not != "" && strings.Contains(got, c.not) {
				t.Errorf("message says %q, which sends the reader to the wrong place: %s", c.not, got)
			}
			if code := guestErrorCode(translateAgentError(errors.New(c.in))); code != c.code {
				t.Errorf("error_code %q, want %q", code, c.code)
			}
		})
	}

	// Anything unclassified is returned as-is: inventing a remedy for an error
	// nobody recognised is how a confidently wrong instruction ships.
	orig := errors.New("failed to connect socket to '/var/run/libvirt/libvirt-sock': Permission denied")
	if got := translateAgentError(orig); !errors.Is(got, orig) || got.Error() != orig.Error() {
		t.Errorf("unrecognised error was rewritten to %q, want the original untouched", got)
	}
}

func TestShellQuote(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain word", "abc", `'abc'`},
		{"embedded single quote", "it's", `'it'\''s'`},
		{"only a single quote", "'", `''\'''`},
		{"command substitution", "$(reboot)", `'$(reboot)'`},
		{"separator", "a; rm -rf /", `'a; rm -rf /'`},
		{"newline", "a\nb", "'a\nb'"},
		{"empty", "", `''`},
	}
	for _, c := range cases {
		if got := shellQuote(c.in); got != c.want {
			t.Errorf("shellQuote(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestShellQuoteIsInertInARealShell checks the quoting against an actual shell
// rather than against our idea of one. Every path and domain id that reaches a
// guest shell goes through shellQuote, and they come from libvirt and from the
// caller — neither is a promise about which characters are in them.
func TestShellQuoteIsInertInARealShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine to check the quoting against")
	}
	values := []string{
		"abc",
		"it's",
		"$(echo pwned)",
		"`echo pwned`",
		"a; echo pwned",
		"a && echo pwned",
		"* ? [a-z]",
		`"double"`,
		`back\slash`,
		"two\nlines",
		"$HOME",
		"/tmp/hauntty",
	}
	for _, v := range values {
		out, err := exec.Command(sh, "-c", "printf %s "+shellQuote(v)).Output()
		if err != nil {
			t.Errorf("sh rejected the quoting of %q: %v", v, err)
			continue
		}
		if string(out) != v {
			t.Errorf("sh saw %q where the value was %q — the quoting is not inert", out, v)
		}
	}
}

func TestProbeAccessNoSudo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: escalation is moot, so --no-sudo has nothing to gate")
	}

	// --no-sudo answers "what can this identity see with no escalation at all",
	// which is only a truthful answer if the gate holds whatever sudoers says
	// about the machine the census runs on.
	a := probeAccess(true)
	if a.Sudo != "disabled" {
		t.Errorf("probeAccess(noSudo=true).Sudo = %q, want \"disabled\"", a.Sudo)
	}
	if a.Root {
		t.Errorf("probeAccess reported root for uid %d", os.Geteuid())
	}

	b := probeAccess(false)
	if b.Sudo == "disabled" {
		t.Error(`probeAccess(noSudo=false) reported "disabled"; that value means the caller asked for it`)
	}
	switch b.Sudo {
	case "ok", "denied", "absent":
	default:
		t.Errorf("probeAccess(noSudo=false).Sudo = %q, not one of ok/denied/absent", b.Sudo)
	}
}

func TestPasswdNames(t *testing.T) {
	names := passwdNames()
	if len(names) == 0 {
		t.Skip("no readable /etc/passwd on this machine")
	}
	// This map turns the uid of a rootless runtime directory into the name that
	// `su` is handed. A wrong name switches to the wrong user, and podman then
	// answers "no such container" — an absence claim, not a permission error.
	if names[0] != "root" {
		t.Errorf("passwdNames()[0] = %q, want \"root\"", names[0])
	}
}

func TestWithOwner(t *testing.T) {
	cs := []protocol.ContainerInfo{
		{Runtime: "podman", Scope: "user", ID: "aaa111", Name: "photos-server"},
		{Runtime: "podman", Scope: "user", ID: "bbb222", Name: "photos-server"},
	}
	got := withOwner(cs, "photos")

	if len(got) != len(cs) {
		t.Fatalf("withOwner returned %d rows, want %d", len(got), len(cs))
	}
	// Two users can run a container with the same name, so the owner is part of
	// its identity — and it is what tells a later `logs` which user to become.
	for _, c := range got {
		if c.Owner != "photos" {
			t.Errorf("container %s (%s) has owner %q, want \"photos\"", c.ID, c.Name, c.Owner)
		}
	}
	if len(withOwner(nil, "photos")) != 0 {
		t.Error("withOwner(nil) invented rows")
	}
}

// A deploy runs as ROOT in the guest, so whatever path it writes ends up
// root-owned. /tmp is sticky, which means the session user can then neither
// replace nor remove that file — and if the path were connect's /tmp/hauntty,
// a single deploy would break `hauntty connect` for that guest permanently.
// Observed live before this was separated.
func TestDeployDestDoesNotCollideWithConnect(t *testing.T) {
	const connectPath = "/tmp/hauntty"
	if defaultGuestDest == connectPath {
		t.Errorf("defaultGuestDest is %q, the path connect scps to; a root-owned file there in a sticky /tmp locks the session user out of connect for that guest",
			defaultGuestDest)
	}
	if !strings.HasPrefix(defaultGuestDest, "/tmp/") {
		t.Errorf("defaultGuestDest = %q; a system path would make deploy an install", defaultGuestDest)
	}

	// Both routes must still be discoverable: a guest can hold a
	// connect-deployed binary, a guest-agent-deployed one, or both.
	var haveConnect, haveDest bool
	for _, p := range guestHaunttyPaths {
		haveConnect = haveConnect || p == connectPath
		haveDest = haveDest || p == defaultGuestDest
	}
	if !haveConnect || !haveDest {
		t.Errorf("guestHaunttyPaths = %v, must search both the deploy destination and connect's path", guestHaunttyPaths)
	}
}

// libvirt rejects an agent command whose JSON carries raw non-ASCII UTF-8
// ("failed to parse JSON: invalid utf-8 string"): every command is
// marshalled as ASCII-only JSON, and says the same thing.
func TestAgentCommandJSONIsASCIIAndRoundTrips(t *testing.T) {
	for _, arg := range []string{
		"echo café", "awk '$1 == \"●\"'", "printf '%s' 'naïve — “quoted” ‑ dash'", "echo 🚀 and 𝔘𝔫𝔦𝔠𝔬𝔡𝔢",
		"plain ascii with \"quotes\", \\backslashes\\ and\ttabs\nnewlines", "<&> html-ish", "日本語 / العربية / Ελληνικά", "",
	} {
		req := map[string]any{"execute": "guest-exec", "arguments": map[string]any{
			"path": "/bin/sh", "arg": []string{"-c", arg}, "capture-output": true}}
		raw, err := agentCommandJSON(req)
		if err != nil {
			t.Fatalf("%q: %v", arg, err)
		}
		for i, b := range raw {
			if b >= 0x80 {
				t.Fatalf("%q: byte %d of the command is not ASCII (0x%02x): %s", arg, i, b, raw)
			}
		}
		var back struct {
			Execute   string `json:"execute"`
			Arguments struct {
				Path string   `json:"path"`
				Arg  []string `json:"arg"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatalf("%q: the escaped command is not valid JSON: %v\n%s", arg, err, raw)
		}
		if back.Execute != "guest-exec" || len(back.Arguments.Arg) != 2 || back.Arguments.Arg[1] != arg {
			t.Errorf("round trip changed the argument:\n sent %q\n got  %q", arg, back.Arguments.Arg)
		}
	}
	// A rune above the BMP is a surrogate pair; ASCII input is untouched.
	bs := string(rune(92)) // a backslash, spelled so no tool rewrites the escapes below
	want := `"` + bs + "ud83d" + bs + "ude80" + bs + "u00e9" + `"`
	if got := string(asciiJSON([]byte(`"` + string(rune(0x1F680)) + string(rune(0xE9)) + `"`))); got != want {
		t.Errorf("asciiJSON = %s, want %s", got, want)
	}
	plain := []byte(`{"execute":"guest-ping"}`)
	if got := asciiJSON(plain); string(got) != string(plain) {
		t.Errorf("ASCII JSON was rewritten: %s", got)
	}
}

// Every way a guest exec fails carries the error_code a client branches on.
func TestGuestExecFailuresAreClassified(t *testing.T) {
	t.Parallel()
	t.Run("deadline", func(t *testing.T) {
		c, dom, _ := testGuest(t)
		_, err := execInGuest(c, &protocol.Request{VM: dom.Name, Cmd: "sleep 30", TimeoutS: 1})
		if code := guestErrorCode(err); code != protocol.ErrGuestDeadline {
			t.Errorf("code %q for %v", code, err)
		}
	})
	t.Run("unpack bound", func(t *testing.T) {
		c, dom, _ := testGuest(t)
		_, err := execInGuest(c, &protocol.Request{VM: dom.Name, Cmd: fmt.Sprintf(`head -c %d /dev/zero`, protocol.MaxGuestExecUnpacked+1)})
		if code := guestErrorCode(err); code != protocol.ErrGuestUnpackBound {
			t.Errorf("code %q for %v", code, err)
		}
	})
	t.Run("agent down", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.mu.Lock()
		agent.connected = false
		agent.mu.Unlock()
		_, err := execInGuest(c, &protocol.Request{VM: dom.Name, Cmd: "true"})
		if code := guestErrorCode(err); code != protocol.ErrGuestAgentUnavailable {
			t.Errorf("code %q for %v", code, err)
		}
	})
	t.Run("no way to bound the output", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		agent.mu.Lock()
		agent.replies["guest-exec-status"] = `{"return": {"exited": true, "exitcode": 125, "out-data": "` + base64.StdEncoding.EncodeToString([]byte(replyMarkNoCap)) + `"}}`
		agent.mu.Unlock()
		_, err := execInGuest(c, &protocol.Request{VM: dom.Name, Cmd: "true"})
		if code := guestErrorCode(err); code != protocol.ErrGuestNoBound || !strings.Contains(err.Error(), "was not run") {
			t.Errorf("code %q for %v", code, err)
		}
	})
}
