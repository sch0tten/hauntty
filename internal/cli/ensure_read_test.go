package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// A file is absent when the daemon says so with a code, or, from a daemon
// that has none, when its whole answer is the errno of that very path.
// "No such file" anywhere else is an error that was not understood, and an
// undo that took it for absence would remove or skip a file.
func TestAbsenceIsAFactAndNotAPhrase(t *testing.T) {
	const p = "/etc/x.conf"
	type answer struct{ code, text string }
	const absent, denied, failed = "absent", "denied", "failed"
	for name, c := range map[string]struct {
		guest bool
		a     answer
		want  string
	}{
		"host, code":                {false, answer{"file_absent", "stat " + p + ": no such file or directory"}, absent},
		"host, no code":             {false, answer{"", "stat " + p + ": no such file or directory"}, absent},
		"host, opened, no code":     {false, answer{"", "open " + p + ": no such file or directory"}, absent},
		"host, another path":        {false, answer{"", "stat /srv/lib.so: no such file or directory"}, failed},
		"host, the session is gone": {false, answer{"session_not_found", "session does not exist"}, failed},
		"host, a wrapped phrase":    {false, answer{"", "sudo: /etc/sudoers: no such file or directory"}, failed},
		"host, denied, code":        {false, answer{"file_denied", "open " + p + ": permission denied"}, denied},
		"host, denied, no code":     {false, answer{"", "open " + p + ": permission denied"}, denied},
		"guest, code":               {true, answer{"file_absent", "open " + p + " in guest: x"}, absent},
		"guest, no code":            {true, answer{"", "open " + p + " in guest: failed to open file '" + p + "' (mode: 'r'): No such file or directory"}, absent},
		"guest, libvirt is gone":    {true, answer{"", "dial unix /run/libvirt/libvirt-sock: connect: no such file or directory"}, failed},
		"guest, no such domain":     {true, answer{"", "guest app01 does not exist"}, failed},
		"guest, denied":             {true, answer{"", "open " + p + " in guest: failed to open file '" + p + "' (mode: 'r'): Permission denied"}, denied},
	} {
		t.Run(name, func(t *testing.T) {
			sudo := false
			d := startScriptedDaemon(t, func(req *protocol.Request, conn *scriptedConn) bool {
				if req.Op != protocol.OpPull && req.Op != protocol.OpGuestPull {
					return false
				}
				sudo = sudo || req.Sudo
				conn.send(&protocol.Response{Op: protocol.OpError, ErrorCode: c.a.code, Error: c.a.text})
				return true
			})
			m := &ensureMachine{Path: "node01", host: &rHost{ref: "node01", t: eachTarget{Sock: d.Sock, Info: protocol.SessionInfo{SID: d.SID}}}}
			if c.guest {
				m.guest = "app01"
			}
			fr, err := realEnsureIO{}.read(m, p, 5*time.Second)
			got := failed
			switch {
			case err == nil && fr.Absent:
				got = absent
			case err == nil:
				got = "read"
			case codeOf(err) == protocol.ErrFileDenied:
				got = denied
			}
			if got != c.want {
				t.Errorf("%s (%v), want %s", got, err, c.want)
			}
			if sudo {
				t.Error("the read asked for sudo: ensure never adds it")
			}
		})
	}
}

// A file the account may not read is a machine the change cannot be applied
// to by this account, and the plan says why.
func TestAFileTheAccountMayNotReadIsCannot(t *testing.T) {
	_, fe := ensureFleet(t)
	fe.boxes["hv1"].readErrs["/etc/motd"] = &codedError{Code: protocol.ErrFileDenied, Msg: "open /etc/motd: permission denied"}
	out, _, _ := runCLI(t, "ensure", "@x-hv1", "--spec", writeSpec(t, motdSpec))
	censustest.MustContain(t, out, "1 cannot ", "permission denied", "ensure adds no sudo")
	if strings.Contains(out, "unread=1") {
		t.Errorf("counted as unread:\n%s", out)
	}
}
