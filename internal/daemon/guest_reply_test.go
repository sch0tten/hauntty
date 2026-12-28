package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Compressed guest replies (guest_reply.go), against the fake agent: what a
// caller gets is what it got before, byte for byte, and what cannot be
// unpacked is said, never passed on.

// gzipOff is `daemon --guest-gzip=false` for one test: the flag and the
// environment it sets are put back after.
func gzipOff(t *testing.T) {
	t.Helper()
	t.Setenv("HAUNTTY_GUEST_GZIP", os.Getenv("HAUNTTY_GUEST_GZIP"))
	SetGuestReplyCompression(false)
	t.Cleanup(func() { SetGuestReplyCompression(true) })
}

// execScripts is every script the guest was asked to run, in order.
func execScripts(t *testing.T, a *fakeAgent) []string {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, c := range a.calls {
		if c.name != "guest-exec" {
			continue
		}
		var in struct {
			Arg []string `json:"arg"`
		}
		if err := json.Unmarshal(c.args, &in); err != nil || len(in.Arg) != 2 {
			t.Fatalf("guest-exec arguments %s (%v)", c.args, err)
		}
		out = append(out, in.Arg[1])
	}
	return out
}

// lastWrapped says whether the last command sent was wrapped.
func lastWrapped(t *testing.T, a *fakeAgent) bool {
	t.Helper()
	_, _, wrapped := lastScript(t, a)
	return wrapped
}

// lastCompressed says whether the last command sent was wrapped and asked
// for compression.
func lastCompressed(t *testing.T, a *fakeAgent) bool {
	t.Helper()
	_, compress, wrapped := lastScript(t, a)
	return wrapped && compress
}

func lastScript(t *testing.T, a *fakeAgent) (string, bool, bool) {
	t.Helper()
	s := execScripts(t, a)
	if len(s) == 0 {
		t.Fatal("no command reached the guest")
	}
	return unwrapGuestReply(s[len(s)-1])
}

// wireBytes is how many bytes of command output the last status reply
// carried, base64 included.
func wireBytes(a *fakeAgent) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastStatusBytes
}

// A command's output, lines and exit status are the same compressed as
// plain, for every kind of output a command writes, and the reply says
// which way it came.
func TestGuestReplyIsWhatThePlainReplyWas(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, script string }{
		{"text", `i=0; while [ $i -lt 3000 ]; do echo "line $i of a listing"; i=$((i+1)); done`},
		{"binary", `cat /srv/blob`},
		{"empty", `true`},
		{"no trailing newline", `printf 'a\nb'`},
		{"blank lines kept", `printf '\n\nx\n\n'`},
		{"stderr only", `echo only-err >&2; echo more >&2`},
		{"both streams and a failing status", `echo to-stdout; echo to-stderr >&2; exit 7`},
		{"an exit status past 255", `exit 300`},
		{"killed by SIGTERM", `echo before; kill -TERM $$`},
		{"killed by SIGKILL", `kill -KILL $$`},
		{"text outside ASCII", `printf '%s\n' 'café ☕ 𝄞'`},
		{"quotes, dollars and the wrapper's own names", `c=mine; rc=7; echo "it's $c $rc"; echo '$c' "\$rc"; printf '%s\n' "$0" | wc -l`},
		{"a background job", `sleep 0.2 & echo started`},
		{"only the three standard descriptors", `ls /dev/fd/ | wc -l`},
		{"a status gzip cannot hide", `yes | head -n 5000; exit 3`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, dom, agent := testGuest(t)
			if err := os.WriteFile(agent.hostPath("/srv/blob"), payload(300<<10), 0o644); err != nil {
				t.Fatal(err)
			}
			pOut, pErr, pRC, pTrunc, err := agentSh(c.l, dom, tc.script, 20*time.Second)
			if err != nil {
				t.Fatalf("plain: %v", err)
			}
			plainWire := wireBytes(agent)
			z, err := agentShReply(c.l, dom, tc.script, 20*time.Second)
			if err != nil {
				t.Fatalf("compressed: %v", err)
			}
			if !lastCompressed(t, agent) || z.reply != protocol.ReplyGzip {
				t.Fatalf("reply=%q: the command was not sent wrapped", z.reply)
			}
			if z.stdout != pOut || z.stderr != pErr || z.rc != pRC || z.truncated != pTrunc {
				t.Errorf("compressed differs from plain:\nstdout %d bytes (plain %d) equal=%v\nstderr %q (plain %q)\nrc %d (plain %d) truncated %v (plain %v)",
					len(z.stdout), len(pOut), z.stdout == pOut, clip(z.stderr, 200), clip(pErr, 200), z.rc, pRC, z.truncated, pTrunc)
			}
			if fmt.Sprint(splitLines(z.stdout)) != fmt.Sprint(splitLines(pOut)) || len(splitLines(z.stderr)) != len(splitLines(pErr)) {
				t.Error("the line arrays differ")
			}
			if tc.name == "text" && wireBytes(agent)*4 > plainWire {
				t.Errorf("text came back in %d bytes compressed, %d plain", wireBytes(agent), plainWire)
			}
			agent.requireSafe(t)
		})
	}
}

// Text past the plain ceiling comes back whole when it compresses under it;
// what would unpack past MaxGuestExecUnpacked is refused, at exactly that
// bound, and the guest keeps its compressed replies.
func TestGuestReplyCarriesMoreUnderTheCeiling(t *testing.T) {
	t.Parallel()
	text := func(n int) string { return fmt.Sprintf(`head -c %d /dev/zero | tr '\0' x`, n) }
	t.Run("past the plain ceiling", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		n := protocol.MaxGuestExecUnpacked
		if _, _, _, _, err := agentSh(c.l, dom, text(n), 20*time.Second); err == nil {
			t.Fatal("the fake carried plain output past its ceiling: this test proves nothing")
		}
		z, err := agentShReply(c.l, dom, text(n), 20*time.Second)
		if err != nil || len(z.stdout) != n || strings.Trim(z.stdout, "x") != "" || z.reply != protocol.ReplyGzip {
			t.Errorf("len=%d reply=%q err=%v", len(z.stdout), z.reply, err)
		}
		agent.requireSafe(t)
	})
	t.Run("exactly at the unpack bound", func(t *testing.T) {
		c, dom, _ := testGuest(t)
		z, err := agentShReply(c.l, dom, text(protocol.MaxGuestExecUnpacked), 20*time.Second)
		if err != nil || len(z.stdout) != protocol.MaxGuestExecUnpacked {
			t.Errorf("len=%d err=%v", len(z.stdout), err)
		}
	})
	t.Run("the bound is for both streams together", func(t *testing.T) {
		c, dom, _ := testGuest(t)
		half := protocol.MaxGuestExecUnpacked / 2
		z, err := agentShReply(c.l, dom, text(half)+"; "+text(half)+" >&2", 20*time.Second)
		if err != nil || len(z.stdout) != half || len(z.stderr) != half {
			t.Errorf("at the bound: %d+%d err=%v", len(z.stdout), len(z.stderr), err)
		}
		z, err = agentShReply(c.l, dom, text(half)+"; "+text(half+1)+" >&2", 20*time.Second)
		if err == nil || z.rc != -1 || z.stdout != "" || !strings.Contains(err.Error(), "unpacks to more than") {
			t.Errorf("one byte past: rc=%d len=%d err=%v", z.rc, len(z.stdout), err)
		}
	})
	t.Run("one byte past the unpack bound", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		z, err := agentShReply(c.l, dom, text(protocol.MaxGuestExecUnpacked+1)+"; exit 4", 20*time.Second)
		if err == nil || z.rc != -1 || z.stdout != "" || !strings.Contains(err.Error(), "unpacks to more than 4 MiB") || !strings.Contains(err.Error(), "exit 4") {
			t.Errorf("rc=%d len=%d err=%v", z.rc, len(z.stdout), err)
		}
		if _, err := agentShReply(c.l, dom, "true", 10*time.Second); err != nil || !lastCompressed(t, agent) {
			t.Errorf("a guest whose output was too large lost its compressed replies (err=%v)", err)
		}
	})
	t.Run("incompressible output past the bound is cut in the guest", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		if err := os.WriteFile(agent.hostPath("/srv/blob"), payload(3500<<10), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, perr := agentSh(c.l, dom, "cat /srv/blob", 20*time.Second)
		if perr == nil || !strings.Contains(perr.Error(), "hauntty guest pull") {
			t.Errorf("unwrapped, libvirt's message limit must be said: %v", perr)
		}
		z, err := agentShReply(c.l, dom, "cat /srv/blob; exit 9", 20*time.Second)
		if err != nil || z.rc != 9 || !z.truncated || z.cut == nil || z.cut.StdoutBytes != 3500<<10 || int(z.cut.StdoutReturned) != len(z.stdout) || len(z.stdout) == 0 || len(z.stdout) >= 3500<<10 {
			t.Errorf("rc=%d len=%d cut=%+v err=%v", z.rc, len(z.stdout), z.cut, err)
		}
		agent.requireSafe(t)
	})
}

// A reply larger than libvirt's agent buffer costs the domain its agent
// channel until it reconnects, which is the access this transport exists to
// not need. Whatever a command writes, with compression on or off, on a
// guest with gzip or without, what reaches the agent stays under
// protocol.MaxGuestReply: the output is cut in the guest, the command's
// exit status is its own, the reply says how much was written and how much
// came back, and the next command to the guest still gets through.
func TestGuestReplyNeverBreaksTheChannel(t *testing.T) {
	const eight = 8 << 20
	for _, tc := range []struct {
		name   string
		off    bool // compression switched off
		noGzip bool
		script string
		out    int // bytes the command writes to stdout
		err    int // and to stderr
	}{
		{name: "plain text, compression off", off: true, script: fmt.Sprintf(`head -c %d /dev/zero | tr '\0' x; exit 3`, eight), out: eight},
		{name: "plain text, no gzip in the guest", noGzip: true, script: fmt.Sprintf(`head -c %d /dev/zero | tr '\0' x; exit 3`, eight), out: eight},
		{name: "output that does not compress", script: fmt.Sprintf(`head -c %d /dev/urandom; exit 3`, eight), out: eight},
		{name: "both streams, compression off", off: true, script: fmt.Sprintf(`head -c %d /dev/urandom; head -c %d /dev/urandom >&2; exit 3`, eight, eight), out: eight, err: eight},
		{name: "stderr alone, does not compress", script: fmt.Sprintf(`head -c %d /dev/urandom >&2; exit 3`, eight), err: eight},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.off {
				gzipOff(t)
			}
			c, dom, agent := testGuest(t)
			agent.noGzip = tc.noGzip
			z, err := agentShReply(c.l, dom, tc.script, 60*time.Second)
			if err != nil {
				t.Fatalf("err=%v", err)
			}
			if wire := wireBytes(agent); wire > protocol.MaxGuestReply*4/3+8 {
				t.Errorf("%d bytes of base64 reached the agent, past the bound", wire)
			}
			if z.rc != 3 || !z.truncated || z.cut == nil {
				t.Fatalf("rc=%d truncated=%v cut=%+v", z.rc, z.truncated, z.cut)
			}
			if z.cut.Bound != protocol.MaxGuestReply || z.cut.StdoutBytes != int64(tc.out) || z.cut.StderrBytes != int64(tc.err) ||
				z.cut.StdoutReturned != int64(len(z.stdout)) || z.cut.StderrReturned != int64(len(z.stderr)) {
				t.Errorf("cut=%+v, returned %d and %d", z.cut, len(z.stdout), len(z.stderr))
			}
			if tc.out > 0 && (len(z.stdout) == 0 || len(z.stdout) > replyShareOut) || tc.err > 0 && (len(z.stderr) == 0 || len(z.stderr) > replyShareErr) {
				t.Errorf("returned %d and %d bytes", len(z.stdout), len(z.stderr))
			}
			if z, err := agentShReply(c.l, dom, "echo still-here", 10*time.Second); err != nil || z.stdout != "still-here\n" {
				t.Errorf("the next command: %q %v", z.stdout, err)
			}
			agent.requireSafe(t)
		})
	}
}

// Up to the bound, compression changes nothing: output that fills each
// stream's plain share comes back whole, byte for byte, in both modes and
// unwrapped alike; one byte more is cut where it does not compress, and the
// cut is said.
func TestGuestReplyUpToTheBoundIsTheSameEitherWay(t *testing.T) {
	c, dom, agent := testGuest(t)
	out, errOut := plainCap(replyShareOut), plainCap(replyShareErr)
	if err := os.WriteFile(agent.hostPath("/srv/o"), payload(out+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agent.hostPath("/srv/e"), payload(errOut + 7)[7:], 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("head -c %d /srv/o; head -c %d /srv/e >&2; exit 4", out, errOut)
	pOut, pErr, pRC, _, err := agentSh(c.l, dom, script, 20*time.Second)
	if err != nil || len(pOut) != out || len(pErr) != errOut {
		t.Fatalf("unwrapped: %d %d %v", len(pOut), len(pErr), err)
	}
	for _, off := range []bool{false, true} {
		t.Run(fmt.Sprint("compression off ", off), func(t *testing.T) {
			if off {
				gzipOff(t)
			}
			z, err := agentShReply(c.l, dom, script, 20*time.Second)
			if err != nil || z.stdout != pOut || z.stderr != pErr || z.rc != pRC || z.truncated || z.cut != nil {
				t.Errorf("equal=%v/%v rc=%d truncated=%v cut=%+v err=%v", z.stdout == pOut, z.stderr == pErr, z.rc, z.truncated, z.cut, err)
			}
		})
	}
	var z shReply
	t.Run("one byte past the plain share", func(t *testing.T) {
		gzipOff(t)
		z, err = agentShReply(c.l, dom, "cat /srv/o; exit 4", 20*time.Second)
	})
	if err != nil || z.stdout != pOut || z.rc != 4 || z.cut == nil || z.cut.StdoutBytes != int64(out+1) || z.cut.StdoutReturned != int64(out) {
		t.Errorf("one byte past the plain share: len=%d cut=%+v err=%v", len(z.stdout), z.cut, err)
	}
	agent.requireSafe(t)
}

// A command that outlives its deadline is the same error either way.
func TestGuestReplyAtTheDeadline(t *testing.T) {
	t.Parallel()
	c, dom, agent := testGuest(t)
	_, _, prc, _, perr := agentSh(c.l, dom, "sleep 30", 300*time.Millisecond)
	z, err := agentShReply(c.l, dom, "sleep 30", 300*time.Millisecond)
	if perr == nil || err == nil || prc != -1 || z.rc != -1 || z.stdout != "" ||
		!strings.Contains(err.Error(), "did not finish within") || err.Error() != perr.Error() {
		t.Errorf("plain rc=%d %v; compressed rc=%d %v", prc, perr, z.rc, err)
	}
	if !lastCompressed(t, agent) {
		t.Error("the command was not sent wrapped")
	}
	agent.requireSafe(t)
}

// A guest without gzip answers plain, the same bytes, and is remembered:
// the next command does not ask for compression, and is bounded all the
// same.
func TestGuestReplyWithoutGzip(t *testing.T) {
	t.Parallel()
	c, dom, agent := testGuest(t)
	agent.noGzip = true
	script := `echo to-stdout; echo to-stderr >&2; exit 5`
	z, err := agentShReply(c.l, dom, script, 10*time.Second)
	if err != nil || z.stdout != "to-stdout\n" || z.stderr != "to-stderr\n" || z.rc != 5 || z.reply != protocol.ReplyPlain {
		t.Fatalf("%+v err=%v", z, err)
	}
	if !lastCompressed(t, agent) {
		t.Error("the first command to a guest not known yet should look for gzip itself")
	}
	z, err = agentShReply(c.l, dom, script, 10*time.Second)
	if err != nil || z.stdout != "to-stdout\n" || z.rc != 5 || z.reply != protocol.ReplyPlain || !lastWrapped(t, agent) || lastCompressed(t, agent) {
		t.Errorf("second command, bounded and not compressed: %+v err=%v compressed=%v", z, err, lastCompressed(t, agent))
	}
	agent.requireSafe(t)
}

// A gzip that fails, a stream that arrives changed, or a gzip that is not
// one: the command ran, its output is said to be lost, nothing of it is
// returned, and the guest is sent plain commands from then on. The status
// is never gzip's.
func TestGuestReplyThatCannotBeUnpacked(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(a *fakeAgent){
		"a gzip that fails":             func(a *fakeAgent) { a.setTool("gzip", "cat >/dev/null; exit 1") },
		"a gzip that copies its input":  func(a *fakeAgent) { a.setTool("gzip", "exec cat") },
		"a stream that arrives changed": func(a *fakeAgent) { a.mangleReply = true },
	} {
		t.Run(name, func(t *testing.T) {
			c, dom, agent := testGuest(t)
			setup(agent)
			z, err := agentShReply(c.l, dom, `i=0; while [ $i -lt 400 ]; do echo "row $i"; i=$((i+1)); done; exit 6`, 10*time.Second)
			if err == nil || z.rc != -1 || z.stdout != "" || z.stderr != "" ||
				!strings.Contains(err.Error(), "could not be unpacked") || !strings.Contains(err.Error(), "the command ran (exit 6)") {
				t.Fatalf("rc=%d stdout=%q err=%v", z.rc, clip(z.stdout, 80), err)
			}
			z, err = agentShReply(c.l, dom, `echo fine; exit 6`, 10*time.Second)
			if err != nil || z.stdout != "fine\n" || z.rc != 6 || z.reply != protocol.ReplyPlain || lastCompressed(t, agent) || !lastWrapped(t, agent) {
				t.Errorf("the next command: %+v err=%v", z, err)
			}
			agent.requireSafe(t)
		})
	}
}

// The off switch: the daemon flag and the environment both send every
// command plain, and capabilities says so.
func TestGuestReplyOffSwitch(t *testing.T) {
	if got := gatherCapabilities().GuestReply; got != protocol.ReplyGzip {
		t.Errorf("capabilities guest_reply=%q with compression on", got)
	}
	for name, off := range map[string]func(t *testing.T){
		"--guest-gzip=false": func(t *testing.T) {
			gzipOff(t)
		},
		"HAUNTTY_GUEST_GZIP=0":   func(t *testing.T) { t.Setenv("HAUNTTY_GUEST_GZIP", "0") },
		"HAUNTTY_GUEST_GZIP=off": func(t *testing.T) { t.Setenv("HAUNTTY_GUEST_GZIP", "off") },
	} {
		t.Run(name, func(t *testing.T) {
			off(t)
			c, dom, agent := testGuest(t)
			z, err := agentShReply(c.l, dom, "echo x", 10*time.Second)
			if err != nil || z.stdout != "x\n" || z.reply != protocol.ReplyPlain || lastCompressed(t, agent) || !lastWrapped(t, agent) {
				t.Errorf("%+v err=%v", z, err)
			}
			if ga := agentProbe(c.l, dom); ga.Reply != protocol.ReplyPlain {
				t.Errorf("agent reply=%q", ga.Reply)
			}
			if got := gatherCapabilities().GuestReply; got != protocol.ReplyPlain {
				t.Errorf("capabilities guest_reply=%q", got)
			}
		})
	}
	t.Setenv("HAUNTTY_GUEST_GZIP", "1")
	if !guestReplyOn() {
		t.Error("HAUNTTY_GUEST_GZIP=1 switched compression off")
	}
}

// The way a reply came is said where a caller looks: on the guest's agent
// (guest ls), on a guest exec result, and on a censused guest.
func TestGuestReplyIsReported(t *testing.T) {
	t.Parallel()
	t.Run("agent probe learns it in its own round trip", func(t *testing.T) {
		c, dom, agent := testGuest(t)
		ga := agentProbe(c.l, dom)
		if ga.Reply != protocol.ReplyGzip || ga.Hostname != "web01" || ga.Arch == "" {
			t.Errorf("%+v", ga)
		}
		if n := agent.count("guest-exec"); n != 1 {
			t.Errorf("the probe ran %d commands, one before", n)
		}
		agent.noGzip = true
		// The look for gzip never fails the probe: hostname and arch stay.
		if ga := agentProbe(c.l, dom); ga.Reply != protocol.ReplyPlain || ga.Hostname != "web01" || ga.Arch == "" {
			t.Errorf("without gzip: %+v", ga)
		}
		// Remembered: the next command does not ask for compression.
		if _, err := agentShReply(c.l, dom, "true", 10*time.Second); err != nil || lastCompressed(t, agent) {
			t.Errorf("err=%v compressed=%v", err, lastCompressed(t, agent))
		}
	})
	t.Run("guest exec", func(t *testing.T) {
		for _, noGzip := range []bool{false, true} {
			c, dom, agent := testGuest(t)
			agent.noGzip = noGzip
			res, err := execInGuest(c, &protocol.Request{VM: dom.Name, Cmd: "echo a; echo b >&2; exit 2"})
			want := protocol.ReplyGzip
			if noGzip {
				want = protocol.ReplyPlain
			}
			if err != nil || res.Reply != want || res.RC != 2 || fmt.Sprint(res.Stdout) != "[a]" || fmt.Sprint(res.Stderr) != "[b]" {
				t.Errorf("noGzip=%v: %+v err=%v", noGzip, res, err)
			}
		}
	})
	t.Run("census", func(t *testing.T) {
		census := func(t *testing.T, noGzip bool) *protocol.VMInfo {
			h := newFakeHypervisor(t)
			web := h.addGuest("web01")
			web.agent.noGzip = noGzip
			answerProbe(web.agent, ubuntuProbe())
			c := h.conn()
			r := &censusRun{o: CensusOpts{NestDepth: 1}}
			inv := &protocol.InventoryInfo{}
			r.gatherVMsOn(c, inv)
			r.nestOn(c, inv, deployBuild("echo a build"))
			r.finish(inv)
			web.agent.requireSafe(t)
			return &inv.VMs[0]
		}
		z, p := census(t, false), census(t, true)
		if z.Agent == nil || z.Agent.Reply != protocol.ReplyGzip || p.Agent == nil || p.Agent.Reply != protocol.ReplyPlain {
			t.Fatalf("agents: %+v / %+v", z.Agent, p.Agent)
		}
		if z.Nested == nil || p.Nested == nil || z.NestedTier != protocol.TierShellProbe {
			t.Fatalf("tier=%q nested=%v/%v", z.NestedTier, z.Nested != nil, p.Nested != nil)
		}
		// When each census was taken is the one field that may differ.
		zn, pn := *z.Nested, *p.Nested
		zn.TakenAt = pn.TakenAt
		zj, _ := json.Marshal(zn)
		pj, _ := json.Marshal(pn)
		if !bytes.Equal(zj, pj) {
			t.Errorf("the census differs:\ncompressed %s\nplain      %s", clip(string(zj), 400), clip(string(pj), 400))
		}
	})
}

// unpackReply on replies made by hand: everything that is not exactly a
// mark, whole streams and an end line is an error, a bomb costs the bound,
// and a stream cut at its cap comes back with what the command wrote.
func TestUnpackReply(t *testing.T) {
	t.Parallel()
	gz := func(s string) []byte { return gzipBytes(t, []byte(s)) }
	join := func(b ...[]byte) []byte { return bytes.Join(b, nil) }
	end := func(rc, o, e int) []byte { return []byte(fmt.Sprintf("%s%d %d %d\n", replyEnd, rc, o, e)) }
	zeros := make([]byte, 64<<20)
	bomb := gzipBytes(t, zeros)
	// A compressed stream that does not compress, cut at stdout's cap.
	big := payload(replyShareOut + 4096)
	bigCut := gz(string(big))[:replyShareOut]
	cases := []struct {
		name     string
		r        execRaw
		out, err string
		reply    string
		bad      string // a word the error must hold; "" = no error
		cut      *protocol.GuestCut
	}{
		{name: "compressed", r: execRaw{out: join([]byte(replyMarkGzip), gz("a\nb\n"), end(0, 4, 2)), err: gz("e\n")}, out: "a\nb\n", err: "e\n", reply: protocol.ReplyGzip},
		{name: "compressed, both empty", r: execRaw{out: join([]byte(replyMarkGzip), gz(""), end(0, 0, 0)), err: gz("")}, reply: protocol.ReplyGzip},
		{name: "plain", r: execRaw{out: join([]byte(replyMarkPlain), []byte("x\x00y"), end(0, 3, 1)), err: []byte("e")}, out: "x\x00y", err: "e", reply: protocol.ReplyPlain},
		{name: "plain, an end line inside the output", r: execRaw{out: join([]byte(replyMarkPlain), []byte(replyEnd+"9 9 9\n"), end(0, len(replyEnd)+6, 0))}, out: replyEnd + "9 9 9\n", reply: protocol.ReplyPlain},
		{name: "plain, cut at its cap", r: execRaw{out: join([]byte(replyMarkPlain), bytes.Repeat([]byte("x"), plainCap(replyShareOut)), end(3, 5<<20, 2)), err: []byte("ee")}, out: strings.Repeat("x", plainCap(replyShareOut)), err: "ee", reply: protocol.ReplyPlain,
			cut: &protocol.GuestCut{Bound: protocol.MaxGuestReply, StdoutBytes: 5 << 20, StdoutReturned: int64(plainCap(replyShareOut)), StderrBytes: 2, StderrReturned: 2}},
		{name: "compressed, cut at its cap", r: execRaw{out: join([]byte(replyMarkGzip), bigCut, end(0, len(big), 0)), err: gz("")}, reply: protocol.ReplyGzip, out: "<prefix>"},
		{name: "the guest has no way to bound it", r: execRaw{out: []byte(replyMarkNoCap)}, bad: "was not run"},
		{name: "no mark", r: execRaw{out: []byte("hello\n")}, bad: "mark"},
		{name: "a mark that is not one", r: execRaw{out: []byte("hauntty-reply zstd\n")}, bad: "mark"},
		{name: "no end line", r: execRaw{out: join([]byte(replyMarkGzip), gz("a")), err: gz("")}, bad: "end line"},
		{name: "an end line that is not one", r: execRaw{out: join([]byte(replyMarkGzip), gz("a"), []byte(replyEnd+"0 x 0\n")), err: gz("")}, bad: "end line"},
		{name: "no stdout stream", r: execRaw{out: join([]byte(replyMarkGzip), end(0, 0, 0)), err: gz("")}, bad: "wrote nothing"},
		{name: "no stderr stream", r: execRaw{out: join([]byte(replyMarkGzip), gz("a"), end(0, 1, 0))}, bad: "stderr"},
		{name: "plain bytes after the mark", r: execRaw{out: join([]byte(replyMarkGzip), []byte("a\n"), end(0, 2, 0)), err: gz("")}, bad: "stdout"},
		{name: "bytes after the stdout stream", r: execRaw{out: join([]byte(replyMarkGzip), gz("a"), []byte("tail"), end(0, 1, 0)), err: gz("")}, bad: "follow"},
		{name: "a second stream after the first", r: execRaw{out: join([]byte(replyMarkGzip), gz("a"), gz("b"), end(0, 1, 0)), err: gz("")}, bad: "follow"},
		{name: "bytes after the stderr stream", r: execRaw{out: join([]byte(replyMarkGzip), gz("a"), end(0, 1, 0)), err: append(gz(""), 'x')}, bad: "follow"},
		{name: "the status was lost", r: execRaw{out: join([]byte(replyMarkGzip), gz("a"), []byte(replyEnd+"- 1 0\n")), err: gz("")}, bad: "exit status"},
		{name: "a stream cut short under its cap", r: execRaw{out: join([]byte(replyMarkGzip), gz(strings.Repeat("abc", 1000))[:30], end(0, 3000, 0)), err: gz("")}, bad: "stdout"},
		{name: "more than the command wrote", r: execRaw{out: join([]byte(replyMarkPlain), []byte("abcdef"), end(0, 3, 0))}, bad: "more than the command wrote"},
		{name: "plain, longer than the cut", r: execRaw{out: join([]byte(replyMarkPlain), bytes.Repeat([]byte("x"), plainCap(replyShareOut)+1), end(0, 9<<20, 0))}, bad: "longer than the wrapper's cut"},
		{name: "a stream cut by the agent", r: execRaw{out: join([]byte(replyMarkGzip), gz("abc")[:12]), err: gz(""), outTrunc: true}, reply: protocol.ReplyGzip},
		{name: "a bomb", r: execRaw{out: join([]byte(replyMarkGzip), bomb, end(0, 64<<20, 0)), err: gz("")}, bad: "unpacks to more than"},
		{name: "a bomb on stderr", r: execRaw{out: join([]byte(replyMarkGzip), gz("a"), end(0, 1, 64<<20)), err: bomb}, bad: "unpacks to more than"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			w, err := unpackReply(tc.r, protocol.MaxGuestExecUnpacked)
			if time.Since(start) > 5*time.Second {
				t.Errorf("took %s", time.Since(start))
			}
			if tc.bad != "" {
				if err == nil || !strings.Contains(err.Error(), tc.bad) || w.stdout != nil || w.stderr != nil {
					t.Errorf("want an error with %q, got out=%q err=%v", tc.bad, clip(string(w.stdout), 40), err)
				}
				return
			}
			if err != nil || w.reply != tc.reply || string(w.stderr) != tc.err {
				t.Fatalf("err=%q reply=%q error=%v", w.stderr, w.reply, err)
			}
			if tc.out == "<prefix>" {
				// Whatever unpacked before the cut, all of it the command's,
				// and the cut says so.
				if len(w.stdout) == 0 || !bytes.HasPrefix(big, w.stdout) || w.cut == nil || w.cut.StdoutBytes != int64(len(big)) || w.cut.StdoutReturned != int64(len(w.stdout)) {
					t.Errorf("len=%d cut=%+v", len(w.stdout), w.cut)
				}
				return
			}
			if string(w.stdout) != tc.out {
				t.Errorf("out=%q", clip(string(w.stdout), 80))
			}
			if fmt.Sprint(w.cut) != fmt.Sprint(tc.cut) {
				t.Errorf("cut=%+v, want %+v", w.cut, tc.cut)
			}
		})
	}
	var over unpackBoundError
	if _, err := unpackReply(execRaw{out: join([]byte(replyMarkGzip), bomb, end(0, 1, 0)), err: gz("")}, protocol.MaxGuestExecUnpacked); !errors.As(err, &over) {
		t.Errorf("a bomb is not an unpackBoundError: %v", err)
	}
}

// The wrapper the fake unwraps is the one the daemon sends, for any script.
func TestGuestReplyScriptRoundTrip(t *testing.T) {
	for _, s := range []string{"", "true", "echo 'a'\"b\"", "it's", "''", "a\nb\n", `\'`} {
		for _, compress := range []bool{false, true} {
			if got, c, ok := unwrapGuestReply(guestReplyScript(s, compress)); !ok || got != s || c != compress {
				t.Errorf("%q came back %q (%v, compress %v)", s, got, ok, c)
			}
		}
	}
}

// Whatever a guest sends, unpacking neither panics nor holds more than the
// bound, and any two streams made into a reply come back as they were.
func FuzzUnpackReply(f *testing.F) {
	gz := func(b []byte) []byte { return gzipBytes(f, b) }
	endLine := func(o, e int) string { return fmt.Sprintf("%s0 %d %d\n", replyEnd, o, e) }
	f.Add([]byte(replyMarkGzip+string(gz([]byte("a\n")))+endLine(2, 0)), gz(nil), false, false, []byte("x"), []byte("y"))
	f.Add([]byte(replyMarkPlain+"z"+endLine(1, 1)), []byte("e"), false, false, []byte{}, []byte{0, 1, 2})
	f.Add([]byte(replyMarkGzip), []byte{}, true, true, []byte("\x1f\x8b"), []byte(replyEnd))
	f.Add([]byte(replyMarkGzip+string(gz([]byte("abc")))+replyEnd+"- - -\n"), gz(nil), false, false, []byte(strings.Repeat("ab", 500)), []byte{})
	f.Add([]byte(replyMarkNoCap), []byte{}, false, false, []byte{}, []byte{})
	f.Fuzz(func(t *testing.T, out, errb []byte, outTrunc, errTrunc bool, a, b []byte) {
		const limit = 1 << 16
		w, err := unpackReply(execRaw{out: out, err: errb, outTrunc: outTrunc, errTrunc: errTrunc}, limit)
		if err == nil && w.reply == protocol.ReplyGzip && len(w.stdout)+len(w.stderr) > limit {
			t.Fatalf("unpacked %d bytes past the bound %d", len(w.stdout)+len(w.stderr), limit)
		}
		if err == nil && w.reply != protocol.ReplyGzip && w.reply != protocol.ReplyPlain {
			t.Fatalf("reply %q", w.reply)
		}
		if err == nil && w.cut != nil && (w.cut.StdoutReturned != int64(len(w.stdout)) || w.cut.StderrReturned != int64(len(w.stderr))) {
			t.Fatalf("cut %+v for %d and %d bytes", w.cut, len(w.stdout), len(w.stderr))
		}
		if len(a)+len(b) > limit {
			return
		}
		w, err = unpackReply(execRaw{out: append(append([]byte(replyMarkGzip), gzipBytes(t, a)...), endLine(len(a), len(b))...), err: gzipBytes(t, b)}, limit)
		if err != nil || !bytes.Equal(w.stdout, a) || !bytes.Equal(w.stderr, b) || w.reply != protocol.ReplyGzip || w.cut != nil {
			t.Fatalf("round trip: %q %q %q %+v %v", w.stdout, w.stderr, w.reply, w.cut, err)
		}
	})
}

// The memory of plain guests forgets after its time, and a guest found with
// gzip again is forgotten at once.
func TestReplyBookForgets(t *testing.T) {
	b := &replyBook{plain: map[libvirt.UUID]time.Time{}}
	var u libvirt.UUID
	u[0] = 0xee
	if b.isPlain(u) {
		t.Fatal("an unknown guest is plain")
	}
	if got := b.learn(u, false); got != protocol.ReplyPlain || !b.isPlain(u) {
		t.Fatalf("learn=%q", got)
	}
	b.plain[u] = time.Now().Add(-replyPlainTTL - time.Second)
	if b.isPlain(u) {
		t.Error("remembered past its time")
	}
	b.learn(u, false)
	if got := b.learn(u, true); got != protocol.ReplyGzip || b.isPlain(u) {
		t.Errorf("learn=%q plain=%v", got, b.isPlain(u))
	}
}

// The wrapper writes nothing in a guest: a census that is read-only stays
// read-only inside it. Every redirection names a descriptor or /dev/null,
// tee's second copy goes to a descriptor, and nothing that makes a file is
// named.
func TestGuestReplyWrapperWritesNothing(t *testing.T) {
	redir := regexp.MustCompile(`[0-9]?>>?\s*(\S+)`)
	for _, m := range redir.FindAllStringSubmatch(guestReplyBody, -1) {
		target := strings.TrimRight(m[1], ";)}")
		if !regexp.MustCompile(`^&[0-9-]$`).MatchString(target) && target != "/dev/null" {
			t.Errorf("the wrapper redirects to %q", m[0])
		}
	}
	for _, m := range regexp.MustCompile(`tee\s+(/\S*)`).FindAllStringSubmatch(guestReplyBody, -1) {
		if m[1] != "/dev/fd/8" {
			t.Errorf("tee writes to %q", m[1])
		}
	}
	for _, word := range []string{"mktemp", "rm ", "mv ", "cp ", "touch", "mkfifo", "/tmp", "dd "} {
		if strings.Contains(guestReplyBody, word) {
			t.Errorf("the wrapper mentions %q", word)
		}
	}
}

// `daemon --guest-gzip=false` reaches every guest command made on the host,
// the narrowed census included: that census is run by a staged copy of the
// client's build in a session's shell, which reads only the environment.
// So the switch is put in the daemon's environment, which every session
// started afterwards inherits, and capabilities and the staged run's
// replies then say the same.
func TestGuestGzipFlagReachesTheSessionShell(t *testing.T) {
	t.Setenv("HAUNTTY_GUEST_GZIP", "")
	gzipOff(t)
	c, sess := newTestController(t)
	done := waitDone(t, runCmd(t, c, sess, 1, `echo "gzip=${HAUNTTY_GUEST_GZIP:-unset}"`, false, 10*time.Second), 5*time.Second)
	if done.RC == nil || *done.RC != 0 {
		t.Fatalf("rc %v", done.RC)
	}
	lines, _ := readOutput(sess, 1, "stdout", 0, 0)
	if len(lines) != 1 || lines[0] != "gzip=0" {
		t.Errorf("a session of a daemon started with --guest-gzip=false sees %v: its staged census would still compress", lines)
	}
	if got := gatherCapabilities().GuestReply; got != protocol.ReplyPlain {
		t.Errorf("capabilities guest_reply=%q", got)
	}
}

// A guest whose census reply would pass the bound (thousands of containers,
// each inspected) is cut in the guest, and the census says so: the guest is
// an honest blind spot naming the bound, never a parse of what was left.
// With compression off it is cut as soon as it passes the plain share; with
// it on, a reply that does not compress under the bound is cut there, or
// refused whole when what was kept would unpack past MaxGuestExecUnpacked.
// Either way the reason names the bound.
func TestCensusReplyPastTheBoundIsABlindSpot(t *testing.T) {
	big := func(compressible bool) string {
		reply := ubuntuProbe()
		var b strings.Builder
		b.WriteString("#S ctr.docker.state\n")
		blob := payload(4 << 20)
		for i := 0; b.Len() < 7<<20; i++ {
			if compressible {
				fmt.Fprintf(&b, " c%07d running 0 always 2001-01-01T00:00:00Z 192.0.2.%d\n", i, i%250)
				continue
			}
			fmt.Fprintf(&b, " c%07d %x\n", i, blob[(i*64)%(len(blob)-64):(i*64)%(len(blob)-64)+64])
		}
		b.WriteString("#R 0\n#E ctr.docker.state\n")
		return strings.Replace(reply, probeEnd, b.String()+probeEnd, 1)
	}
	for _, tc := range []struct {
		name         string
		off          bool
		compressible bool
	}{
		{"compression off", true, true},
		{"output that does not compress", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.off {
				gzipOff(t)
			}
			h := newFakeHypervisor(t)
			web := h.addGuest("web01")
			answerProbe(web.agent, big(tc.compressible))
			c := h.conn()
			r := &censusRun{o: CensusOpts{NestDepth: 1}}
			inv := &protocol.InventoryInfo{}
			r.gatherVMsOn(c, inv)
			r.nestOn(c, inv, deployBuild("echo a build"))
			r.finish(inv)
			vm := inv.VMs[0]
			if vm.Nested != nil || !strings.Contains(vm.NestNote, "cut at the guest reply bound") && !strings.Contains(vm.NestNote, "the bound on a compressed guest reply") {
				t.Errorf("nested=%v note=%q: a cut reply must be a blind spot that names the bound", vm.Nested != nil, vm.NestNote)
			}
			if inv.Visibility == nil || inv.Visibility.Complete {
				t.Errorf("visibility %+v: the census calls itself complete", inv.Visibility)
			}
			web.agent.requireSafe(t)
		})
	}
}
