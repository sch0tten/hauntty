package cli

import (
	"errors"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestSecondsDurationAcceptsBareSeconds(t *testing.T) {
	var d time.Duration
	v := newSecondsDuration(&d, time.Minute)
	for in, want := range map[string]time.Duration{
		"650": 650 * time.Second, "1.5": 1500 * time.Millisecond, "15m": 15 * time.Minute, "2h": 2 * time.Hour, "90s": 90 * time.Second,
	} {
		if err := v.Set(in); err != nil || d != want {
			t.Errorf("Set(%q) = %v, %v; want %v", in, d, err, want)
		}
	}
	for _, bad := range []string{"-5", "soon", "10 minutes"} {
		if err := v.Set(bad); err == nil {
			t.Errorf("Set(%q) should fail", bad)
		}
	}
}

// A refusal a daemon made reaches the caller with the daemon's code, for
// every verb that prints a daemon's error: a --json caller branches on
// error_code, and a refusal without one reads as an unknown failure.
func TestADaemonsErrorKeepsItsCode(t *testing.T) {
	err := daemonError(&protocol.Response{Op: protocol.OpError, ErrorCode: "no_such_seq", Error: "session work has no command 9", Seq: 9})
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "no_such_seq" || ce.Msg != "session work has no command 9" || ce.Seq != 9 {
		t.Errorf("err = %#v, want a coded error carrying the daemon's code and text", err)
	}
	if err := daemonError(&protocol.Response{Op: protocol.OpError, Error: "boom"}); errors.As(err, &ce) || err.Error() != "boom" {
		t.Errorf("an error without a code: %#v", err)
	}

	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		switch req.Op {
		case protocol.OpPoll, protocol.OpWait, protocol.OpPeek:
			c.send(&protocol.Response{Op: protocol.OpError, ErrorCode: "usage", Error: "refused by the daemon"})
			return true
		}
		return false
	})
	for _, args := range [][]string{
		{"poll", "-s", d.SID, "--seq", "1"},
		{"wait", "-s", d.SID, "--seq", "1"},
		{"peek", "-s", d.SID},
	} {
		_, _, err := runCLI(t, args...)
		if !errors.As(err, &ce) || ce.Code != "usage" || ce.Msg != "refused by the daemon" {
			t.Errorf("%v: err = %#v, want the daemon's refusal with its code", args, err)
		}
	}
}
