package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// A base directory is taken by the shell exactly as it is named, whatever
// characters the name has: the wrapper carries the session directory, its
// token and its ready file as single-quoted words. With Go's %q (a
// double-quoted string) bash expanded the $ and the backticks in such a
// name, so the wrapper wrote its ready file and records somewhere else and
// the session never came up.
func TestSessionWorksUnderABaseDirWithShellCharacters(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"with space",
		"dollar$HOME",
		"tick`true`",
		`quote'single`,
		`quote"double`,
		`back\slash`,
	} {
		t.Run(name, func(t *testing.T) {
			base := filepath.Join(testenv.ShortDir(t), name)
			if err := os.Mkdir(base, 0o700); err != nil {
				t.Fatal(err)
			}
			c := NewController(base)
			sess, err := NewSession(base)
			if err != nil {
				t.Fatalf("NewSession under %q: %v", base, err)
			}
			c.AddSession(sess)
			c.PrimarySID = sess.SID
			t.Cleanup(func() { sess.Kill() })
			if !strings.HasPrefix(sess.Dir, base+string(filepath.Separator)) {
				t.Fatalf("session dir %q is not under %q", sess.Dir, base)
			}

			res := runCmd(t, c, sess, 1, "echo quoted-ok", false, 10*time.Second)
			done := waitDone(t, res, 10*time.Second)
			if done.RC == nil || *done.RC != 0 {
				t.Fatalf("rc = %v, want 0", done.RC)
			}
			out, err := os.ReadFile(filepath.Join(sess.Dir, "cmd.1", "stdout"))
			if err != nil || strings.TrimSpace(string(out)) != "quoted-ok" {
				t.Errorf("record under the literal directory: %q, %v", out, err)
			}
		})
	}
}

// The whole stdin payload is masked from four bytes: the caller said it
// is secret. Its parts (lines, KEY=VALUE values) are masked from
// minSecretLen characters, so that "yes" on a line of its own does not
// erase every "yes" in the output.
func TestStdinMaskCoversAShortWholePayload(t *testing.T) {
	for _, payload := range []string{"1234\n", "4821", " 'k9xz' \n"} {
		want := strings.Trim(strings.TrimSpace(payload), `"'`)
		got := stdinSecrets([]byte(payload))
		found := false
		for _, s := range got {
			found = found || s == want
		}
		if !found {
			t.Errorf("stdinSecrets(%q) = %q, want the whole payload %q among them", payload, got, want)
		}
		masked, n := redactBytes([]byte("pin accepted: "+want+"\n"), got, false)
		if n != 1 || strings.Contains(string(masked), want) {
			t.Errorf("payload %q echoed back was not masked: %q", payload, masked)
		}
	}
	// A payload of fewer than four bytes masks nothing: the mask would
	// rewrite every such byte the command prints.
	for _, payload := range []string{"y\n", "1", "yes\n", " 'no' "} {
		if got := stdinSecrets([]byte(payload)); len(got) != 0 {
			t.Errorf("stdinSecrets(%q) = %q, want no mask", payload, got)
		}
	}
	// A whitespace-only payload masks nothing, and a short line inside a
	// longer payload is not masked on its own.
	if got := stdinSecrets([]byte(" \n\t\n")); len(got) != 0 {
		t.Errorf("a blank payload produced masks %q", got)
	}
	got := stdinSecrets([]byte("yes\nTOKEN=Tr0ub4dor&3\n"))
	for _, s := range got {
		if s == "yes" {
			t.Errorf("a 3-character line of a longer payload is masked on its own: %q", got)
		}
	}
}

// A request that runs or writes something in a guest as root is a client at
// work on this host: it counts as activity, so a daemon is not reaped as
// orphaned while a client drives its guests. Listing guests and reading from
// one are observations; a census is one unless it deploys.
func TestGuestWritesAreActivity(t *testing.T) {
	routeNoLibvirt(t, false)
	h := routeStart(t, time.Hour)
	c := h.dial(t)
	for _, req := range []*protocol.Request{
		{Op: protocol.OpGuestExec, VM: "vm01", Cmd: "id"},
		{Op: protocol.OpGuestDeploy, VM: "vm01"},
		{Op: protocol.OpGuestPush, VM: "vm01", Path: "/etc/x", Data: []byte("x")},
	} {
		_, before := h.d.leaseState()
		time.Sleep(5 * time.Millisecond)
		c.do(req)
		if _, after := h.d.leaseState(); !after.After(before) {
			t.Errorf("%s (deploy %v) did not count as client activity", req.Op, req.NestDeploy)
		}
	}
	// A census that deploys is activity once admitted. It is checked on the
	// route, since a valid census would run the collectors here, and an
	// invalid one is refused before admission (TestARefusedRequestIsNotActivity).
	inv := routes[protocol.OpInventory]
	deploy := &protocol.Request{Op: protocol.OpInventory, NestAgent: true, NestDeploy: true}
	if inv.check(deploy) != nil || !inv.activityIf(deploy) {
		t.Error("a valid census with nest_deploy is not admitted as activity")
	}
	for _, req := range []*protocol.Request{
		{Op: protocol.OpGuestList},
		{Op: protocol.OpGuestPull, VM: "vm01", Path: "/etc/x"},
		{Op: protocol.OpInventory, NestAgent: true, GuestParallel: 4096},
	} {
		_, before := h.d.leaseState()
		time.Sleep(5 * time.Millisecond)
		c.do(req)
		if _, after := h.d.leaseState(); !after.Equal(before) {
			t.Errorf("%s moved the idle clock", req.Op)
		}
	}
}
