package cli

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The captured state: what a capture prints on stdout, whole or not at all.

// listSpec changes a list a machine keeps (kv "list", its entries joined
// with "|"): dump prints it, one entry a line, and load takes it on stdin.
const listSpec = "name list\nintent an empty list\ncheck kv-is list -\ncapture dump\napply kv-set list -\nundo load\nnot-shown nothing else\n"

func withList(fe *fakeEnsure, entries map[string]string) {
	for m, l := range entries {
		fe.boxes[m].kv["list"] = l
	}
	fe.cmds["dump"] = func(b *fakeBox, _ string) (int, []string) {
		return 0, append([]string{"2>dump: a warning"}, strings.Split(b.kv["list"], "|")...)
	}
	fe.cmds["load"] = func(b *fakeBox, stdin string) (int, []string) {
		b.kv["list"] = strings.ReplaceAll(strings.TrimSuffix(stdin, "\n"), "\n", "|")
		return 0, nil
	}
}

func longList(n int) string {
	var out []string
	for i := range n {
		out = append(out, fmt.Sprintf("entry %03d of it's list", i))
	}
	return strings.Join(out, "|")
}

// A state of any length up to the bound comes back whole, without what the
// capture said on stderr.
func TestACapturedStateIsRestoredWhole(t *testing.T) {
	for _, m := range []string{"hv1", "hv1/app-1"} {
		t.Run(strings.ReplaceAll(m, "/", "_"), func(t *testing.T) {
			_, fe := ensureFleet(t)
			withList(fe, map[string]string{m: longList(300)})
			before := fe.boxes[m].snapshot()
			_, h := planOf(t, "@x-"+m, "--spec", writeSpec(t, listSpec))
			mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
			mustCLI(t, "undo", "{{c1}}", "--yes")
			if ok, diff := sameBytes(before, fe.boxes[m].snapshot()); !ok {
				t.Errorf("not as it was:\n%s", diff)
			}
		})
	}
}

// rawSpec keeps a value as its bytes (kv "raw"): show prints them as they
// are, and put makes them exactly what is on its stdin.
const rawSpec = "name raw\nintent a value\ncheck kv-is raw new\ncapture show\napply kv-set raw new\nundo put\nnot-shown nothing else\n"

func withRaw(fe *fakeEnsure, m, v string) *fakeBox {
	b := fe.boxes[m]
	b.kv["raw"] = v
	fe.cmds["show"] = func(b *fakeBox, _ string) (int, []string) {
		return 0, strings.Split(b.kv["raw"]+noNewline, "\n")
	}
	fe.cmds["put"] = func(b *fakeBox, stdin string) (int, []string) {
		b.kv["raw"] = stdin
		return 0, nil
	}
	return b
}

// A state is its bytes: nothing, one newline, and a text with and without a
// final newline are four states, and each is restored as it was.
func TestACapturedStateIsItsBytes(t *testing.T) {
	digests := map[string]string{}
	for _, m := range []string{"hv1", "hv1/app-1"} {
		for name, state := range map[string]string{"nothing": "", "a newline": "\n", "no final newline": "a", "a final newline": "a\n", "two": "a\n\n", "a CR": "a\r"} {
			t.Run(strings.ReplaceAll(m, "/", "_")+" "+name, func(t *testing.T) {
				_, fe := ensureFleet(t)
				b := withRaw(fe, m, state)
				_, h := planOf(t, "@x-"+m, "--spec", writeSpec(t, rawSpec))
				mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
				if got := b.kv["raw"]; got != state {
					t.Fatalf("the rehearsal left %q, and it was %q", got, state)
				}
				mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
				censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}", "--yes"), "1/1 undone   on: "+m+"\n")
				if got := b.kv["raw"]; got != state {
					t.Errorf("undone, with %q, and it was %q", got, state)
				}
				rec, _ := findHandle("c1")
				d := rec.Change.Converge.Machines[0].StateBefore
				if d != sha256Hex([]byte(state)) {
					t.Errorf("the proof's digest is not of the bytes: %s", d)
				}
				digests[m+d] = name
			})
		}
	}
	if len(digests) != 12 {
		t.Errorf("states that are told apart: %v", digests)
	}
}

// A state past the bound, or one that cannot be carried exactly, fails the
// capture with the reason: nothing is touched.
func TestAStateThatCannotBeKeptWholeFailsTheCapture(t *testing.T) {
	for name, c := range map[string]struct{ m, state, why string }{
		"over the bound":     {"hv1", strings.Repeat("x", 300<<10), "more than 262144 bytes"},
		"too long to return": {"hv1/app-1", strings.Repeat("y", 200<<10), "could not be handed back to the undo"},
		"not text":           {"hv1/app-1", "a\uFFFDb", "not valid UTF-8"},
		"a NUL":              {"hv1", "a\x00b", "a NUL byte"},
	} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			withList(fe, map[string]string{c.m: c.state})
			before := fe.boxes[c.m].snapshot()
			_, h := planOf(t, "@x-"+c.m, "--spec", writeSpec(t, listSpec))
			out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			if exitCodeOf(err) != 1 {
				t.Errorf("exit %d", exitCodeOf(err))
			}
			censustest.MustContain(t, out, "# not rehearsed: failed at capture", c.why, "undo: nothing to undo")
			if fe.boxes[c.m].snapshot() != before {
				t.Error("the machine was touched")
			}
		})
	}
}

// On a host the state goes to the undo on its stdin, which is never
// recorded, and not on the command line, which is.
func TestTheStateIsNotOnAHostsCommandLine(t *testing.T) {
	_, fe := ensureFleet(t)
	withList(fe, map[string]string{"hv1": "marker-of-the-state"})
	_, h := planOf(t, "@x-hv1", "--spec", writeSpec(t, listSpec))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	for _, l := range fe.cmdlines {
		if strings.Contains(l, "marker-of-the-state") {
			t.Errorf("a command line carries the state: %s", l)
		}
	}
	if fe.boxes["hv1"].kv["list"] != "marker-of-the-state" {
		t.Errorf("after the rehearsal: %v", fe.boxes["hv1"].kv)
	}
}

// The real transport to a host: a state is read back in as many pages as it
// has and checked against the daemon's count, and goes out as the exec's
// stdin.
func TestAHostsStateOverTheWire(t *testing.T) {
	var lines []string
	for i := range 4500 {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	lines = append(lines, captureMark)
	counted := len(lines)
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		switch req.Op {
		case protocol.OpExec:
			rc := 0
			c.send(&protocol.Response{Op: protocol.OpAck, Seq: 3})
			c.send(&protocol.Response{Op: protocol.OpDone, Seq: 3, RC: &rc, StdoutLines: counted})
		case protocol.OpRead:
			end := min(req.Offset+req.Limit, len(lines))
			c.send(&protocol.Response{Op: protocol.OpData, DataLines: lines[min(req.Offset, end):end]})
		default:
			return false
		}
		return true
	})
	m := &ensureMachine{Path: "node01", host: &rHost{label: "node01", t: eachTarget{Sock: d.Sock, Info: protocol.SessionInfo{SID: d.SID}}}}
	state, r := realEnsureIO{}.capture(m, "capture", "dump", 10*time.Second)
	if want := strings.TrimSuffix(strings.Join(lines, "\n"), captureMark); !r.ok() || string(state) != want {
		t.Fatalf("%d of %d bytes; %+v", len(state), len(want), r)
	}
	if r := (realEnsureIO{}).run(m, "undo", "load", state, 10*time.Second); !r.ok() {
		t.Fatalf("undo: %+v", r)
	}
	if r := (realEnsureIO{}).run(m, "undo", "load", []byte{}, 10*time.Second); !r.ok() {
		t.Fatalf("undo: %+v", r)
	}
	ex := d.requests(protocol.OpExec)
	if !strings.HasSuffix(ex[0].Cmd, captureCommand("dump")) {
		t.Errorf("the capture's line: %q", ex[0].Cmd)
	}
	if string(ex[1].Stdin) != string(state) || strings.Contains(ex[1].Cmd, "line 7") {
		t.Errorf("the undo's exec: %d bytes of stdin, cmd %.80q", len(ex[1].Stdin), ex[1].Cmd)
	}
	if !strings.HasSuffix(ex[2].Cmd, "{\nload\n} </dev/null") {
		t.Errorf("an empty state is not an end of file: %q", ex[2].Cmd)
	}
	lines[len(lines)-1] = "line"
	if state, r := (realEnsureIO{}).capture(m, "capture", "dump", 10*time.Second); r.ok() || state != nil || !strings.Contains(r.why(), "did not come back whole") {
		t.Errorf("a state with no mark at its end: %+v", r)
	}
	counted++
	if state, r := (realEnsureIO{}).capture(m, "capture", "dump", 10*time.Second); r.ok() || state != nil || !strings.Contains(r.why(), "could not be read back whole") {
		t.Errorf("a state with a line missing: %+v", r)
	}
}

// A check's reason is its last line, however much it printed before it.
func TestTheReasonOfALongCheckIsItsLastLine(t *testing.T) {
	_, fe := ensureFleet(t)
	fe.cmds["probe"] = func(*fakeBox, string) (int, []string) {
		return specCannotApplyRC, append(strings.Split(longList(50), "|"), "no such device")
	}
	out, _ := planOf(t, "@x-hv1/app-1", "--check", "probe", "--apply", "true", "--undo", "true", "--not-shown", "x")
	censustest.MustContain(t, out, "1 cannot apply reason=\"no such device\"")
}
