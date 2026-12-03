package cli

import (
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// A flag value means one thing on every verb that takes it. --idle is the
// idle limit of the caller's auto sessions: given, it is that value, 0
// included (every one of yours); not given, HAUNTTY_AUTO_IDLE, else 15m.
func TestIdleZeroMeansZeroOnEveryVerb(t *testing.T) {
	t.Setenv("HAUNTTY_AUTO_IDLE", "")
	for verb, mk := range map[string]func(*frontOptions) *cobra.Command{"ask": newAskCmd, "run": newRunCmd, "gc": newGcCmd} {
		for _, tc := range []struct {
			args []string
			want time.Duration
		}{
			{[]string{"--idle", "0"}, 0},
			{[]string{"--idle", "3m"}, 3 * time.Minute},
			{nil, frontIdleDefault},
		} {
			o := &frontOptions{exec: defaultExecOptions()}
			cmd := mk(o)
			if err := cmd.ParseFlags(tc.args); err != nil {
				t.Fatalf("%s %v: %v", verb, tc.args, err)
			}
			if got := o.idleLimit(); got != tc.want {
				t.Errorf("%s %v: idle limit %s, want %s", verb, tc.args, got, tc.want)
			}
		}
	}
	t.Setenv("HAUNTTY_AUTO_IDLE", "7m")
	o := &frontOptions{exec: defaultExecOptions()}
	if err := newAskCmd(o).ParseFlags(nil); err != nil || o.idleLimit() != 7*time.Minute {
		t.Errorf("HAUNTTY_AUTO_IDLE: %s, %v", o.idleLimit(), err)
	}
}

// --max-age is an age bound wherever it is taken: a census older than the
// value is refused. 0 accepts none; it does not mean "any age".
func TestMaxAgeZeroAcceptsNoSavedCensus(t *testing.T) {
	fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/web-1", "port tcp/80")
	if _, err := freshLastCensus(invMaxAgeDefault, "an answer"); err != nil {
		t.Fatalf("a fresh census was refused: %v", err)
	}
	if _, err := freshLastCensus(0, "an answer"); err == nil {
		t.Error("--max-age 0 accepted a saved census")
	}
}

// On ask, --max-age bounds one thing: how old a saved census it answers from
// may be. Given 0, none; not given, 5m.
func TestAskMaxAgeBoundsOnlyTheSavedCensus(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want time.Duration
	}{
		{[]string{"--max-age", "0"}, 0},
		{[]string{"--max-age", "1h"}, time.Hour},
		{nil, frontMaxAgeDefault},
	} {
		o := &frontOptions{}
		if err := newAskCmd(o).ParseFlags(tc.args); err != nil {
			t.Fatal(err)
		}
		if got := o.savedMaxAge(); got != tc.want {
			t.Errorf("%v: saved census bound %s, want %s", tc.args, got, tc.want)
		}
	}
}
