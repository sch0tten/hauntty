package cli

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The background child of `hauntty daemon` is started with what the operator
// asked for, and with nothing else: the resident inventory is a flag, so it
// reaches the child as its two flags, and never when it was not asked for.
func TestDaemonChildArgsCarriesTheResidentFlagsOnlyWhenAsked(t *testing.T) {
	off := daemonChildArgs(&daemonOptions{baseDir: "/b", orphanGrace: 5 * time.Minute, guestGzip: true})
	if want := []string{"daemon", "--base-dir", "/b", "--orphan-grace", "5m0s"}; !reflect.DeepEqual(off, want) {
		t.Errorf("off: got %q, want %q", off, want)
	}
	on := daemonChildArgs(&daemonOptions{
		baseDir: "/b", name: "x", orphanGrace: 5 * time.Minute, guestGzip: false,
		residentInventory: true, residentInterval: 90 * time.Second,
	})
	want := []string{"daemon", "--base-dir", "/b", "--name", "x", "--orphan-grace", "5m0s", "--guest-gzip=false", "--resident-inventory", "--resident-interval", "1m30s"}
	if !reflect.DeepEqual(on, want) {
		t.Errorf("on: got %q, want %q", on, want)
	}
}

// The inventory is off unless asked, and asked without an interval means the
// interval the daemon itself uses: the flag default is that same constant, so
// the two cannot drift apart.
func TestDaemonResidentFlagsDefaultToOffAndToTheDaemonInterval(t *testing.T) {
	cmd := newDaemonCmd(&daemonOptions{})
	for _, tc := range []struct{ flag, def string }{
		{"resident-inventory", "false"},
		{"resident-interval", "1m0s"},
	} {
		f := cmd.Flags().Lookup(tc.flag)
		if f == nil {
			t.Fatalf("daemon has no --%s", tc.flag)
		}
		if f.DefValue != tc.def {
			t.Errorf("--%s defaults to %q, want %q", tc.flag, f.DefValue, tc.def)
		}
	}
}

// An interval under the minimum would hammer libvirtd: it is refused at the
// start of RunE, before a log file, a daemon or a child — the base directory
// the command was given stays as empty as it was handed over.
func TestDaemonResidentIntervalUnderTheMinimumIsRefused(t *testing.T) {
	o := &daemonOptions{}
	cmd := newDaemonCmd(o)
	dir := t.TempDir()
	cmd.SetArgs([]string{"--base-dir", dir, "--resident-inventory", "--resident-interval", "2s"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "under the minimum") {
		t.Fatalf("err = %v, want the refusal of the interval", err)
	}
	if want := "daemon: --resident-interval 2s is under the minimum of 10s"; err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
	entries, derr := os.ReadDir(dir)
	if derr != nil {
		t.Fatal(derr)
	}
	if len(entries) != 0 {
		t.Errorf("the refusal left %d entries behind: %v", len(entries), entries)
	}
}

// An interval the daemon accepts is refused only by its own bound: with the
// inventory off, the shortest interval means nothing and asks for nothing.
func TestDaemonResidentIntervalOfItsOwnIsNotRefusedWhileInventoryIsOff(t *testing.T) {
	got := daemonChildArgs(&daemonOptions{baseDir: "/b", orphanGrace: 5 * time.Minute, guestGzip: true, residentInterval: time.Second})
	for _, a := range got {
		if strings.Contains(a, "resident") {
			t.Fatalf("child args %q carry a resident flag that was never asked for", got)
		}
	}
}
