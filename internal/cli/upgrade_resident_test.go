package cli

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/sshx"
)

// A restart starts the new daemon with what the call typed, and carries a
// flag it did not type over from the daemon it replaces, as that daemon
// reports it. The flag has to reach the bootstrap on every path of the
// restart.

func TestRestartFlagsCarryOverWhatWasNotTyped(t *testing.T) {
	on := sshx.DaemonFlags{ResidentInventory: true}
	for _, c := range []struct {
		name        string
		rf          restartFlags
		oldResident bool
		want        sshx.DaemonFlags
		carried     []string
	}{
		{"not typed, old had it: carried", restartFlags{}, true, on, []string{"resident-inventory"}},
		{"not typed, old did not: off", restartFlags{}, false, sshx.DaemonFlags{}, nil},
		{"typed on, old did not: on", restartFlags{typed: on, residentTyped: true}, false, on, nil},
		{"typed on, old had it: on, typed", restartFlags{typed: on, residentTyped: true}, true, on, nil},
		{"typed =false, old had it: dropped", restartFlags{residentTyped: true}, true, sshx.DaemonFlags{}, nil},
	} {
		got, carried := c.rf.resolve(c.oldResident)
		if got != c.want || !reflect.DeepEqual(carried, c.carried) {
			t.Errorf("%s: got %+v carried %v, want %+v carried %v", c.name, got, carried, c.want, c.carried)
		}
	}
}

func TestUpgradeDaemonCarriesTheResidentInventoryOver(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real daemons")
	}
	t.Setenv("HOME", t.TempDir())
	useStateDir(t)
	saved, savedReap := bootstrapHost, reapAfterKill
	t.Cleanup(func() { bootstrapHost, reapAfterKill = saved, savedReap })
	reapAfterKill = func() {}
	var saw []sshx.DaemonFlags
	bootstrapHost = func(host, bin, name string, flags sshx.DaemonFlags) (*sshx.BootstrapResult, error) {
		saw = append(saw, flags)
		sid, sock := startTestDaemon(t, orStr(name, "p"))
		return &sshx.BootstrapResult{SID: sid, SockPath: sock, Host: host, Started: true}, nil
	}

	restart := func(host, primary string, oldResident bool, rf restartFlags) *upgradeOutcome {
		t.Helper()
		var sock string
		if oldResident {
			_, sock = startTestDaemonResident(t, primary)
		} else {
			_, sock = startTestDaemon(t, primary)
		}
		out, err := upgradeDaemon(host, sock, "", "", false, rf)
		if err != nil {
			t.Fatalf("upgrade %s: %v", host, err)
		}
		return out
	}

	typedOn := restartFlags{typed: sshx.DaemonFlags{ResidentInventory: true}, residentTyped: true}
	o1 := restart("node01", "p1", false, typedOn)                          // typed: on
	o2 := restart("node02", "p2", false, restartFlags{})                   // nothing to carry: off
	o3 := restart("node03", "p3", true, restartFlags{})                    // carried from the old daemon
	o4 := restart("node03", "p4", true, restartFlags{residentTyped: true}) // typed =false: dropped

	if len(saw) != 4 {
		t.Fatalf("each restart bootstraps once: %+v", saw)
	}
	if !saw[0].ResidentInventory || len(o1.Carried) != 0 {
		t.Errorf("--resident-inventory must reach the restarted daemon: %+v %v", saw[0], o1.Carried)
	}
	if saw[1].ResidentInventory || len(o2.Carried) != 0 {
		t.Errorf("a daemon started without it comes back without it: %+v %v", saw[1], o2.Carried)
	}
	if !saw[2].ResidentInventory || !reflect.DeepEqual(o3.Carried, []string{"resident-inventory"}) || !o3.Flags.ResidentInventory {
		t.Errorf("a daemon started with it must come back with it, and say it was carried: %+v %+v", saw[2], o3)
	}
	if saw[3].ResidentInventory || len(o4.Carried) != 0 {
		t.Errorf("--resident-inventory=false must drop it: %+v %v", saw[3], o4.Carried)
	}
}

func TestUpgradeViaRemoteCLICarriesTheDaemonFlags(t *testing.T) {
	savedProbe, savedStop, savedBoot := probeRemote, stopRemoteDaemon, bootstrapHost
	t.Cleanup(func() { probeRemote, stopRemoteDaemon, bootstrapHost = savedProbe, savedStop, savedBoot })
	stopRemoteDaemon = func(host, sid string) error { return nil }
	var probe sshx.RemoteState
	probeRemote = func(string) (sshx.RemoteState, error) { return probe, nil }
	var saw []sshx.DaemonFlags
	bootstrapHost = func(host, bin, name string, flags sshx.DaemonFlags) (*sshx.BootstrapResult, error) {
		saw = append(saw, flags)
		// Nothing is restored through this socket (it is not listening): the
		// test is about the flags the bootstrap was given.
		return &sshx.BootstrapResult{SID: "fresh", SockPath: filepath.Join(t.TempDir(), "dead.sock"),
			Host: host, Started: true}, nil
	}
	typedOn := restartFlags{typed: sshx.DaemonFlags{ResidentInventory: true}, residentTyped: true}
	live := sshx.RemoteState{PrimarySID: "p", List: []sshx.RemoteSession{{SID: "p", Name: "infra", Primary: true}}}

	// The daemon ended since the plan: a plain bootstrap, with the typed flags.
	probe = sshx.RemoteState{}
	if _, err := upgradeViaRemoteCLI("node01", false, typedOn); err != nil {
		t.Fatal(err)
	}
	// A live daemon: stopped over ssh, then started again with the flags.
	probe = live
	if _, err := upgradeViaRemoteCLI("node02", true, typedOn); err != nil {
		t.Fatal(err)
	}
	// A live daemon the remote list -v reports with the flag, nothing typed:
	// carried over.
	probe = live
	probe.ResidentInventory = true
	out, err := upgradeViaRemoteCLI("node03", true, restartFlags{})
	if err != nil {
		t.Fatal(err)
	}

	if len(saw) != 3 {
		t.Fatalf("every path bootstraps once: %+v", saw)
	}
	for i, f := range saw {
		if !f.ResidentInventory {
			t.Errorf("restart %d must get --resident-inventory: %+v", i, f)
		}
	}
	if !reflect.DeepEqual(out.Carried, []string{"resident-inventory"}) {
		t.Errorf("the carried flag must be reported: %+v", out)
	}
}

func TestExecuteUpgradePassesTheDaemonFlagsToAHostWithNoDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real daemons")
	}
	t.Setenv("HOME", t.TempDir())
	useStateDir(t)
	saved := bootstrapHost
	t.Cleanup(func() { bootstrapHost = saved })
	var saw []sshx.DaemonFlags
	bootstrapHost = func(host, bin, name string, flags sshx.DaemonFlags) (*sshx.BootstrapResult, error) {
		saw = append(saw, flags)
		sid, sock := startTestDaemon(t, orStr(name, "p"))
		return &sshx.BootstrapResult{SID: sid, SockPath: sock, Host: host, Started: true}, nil
	}

	r := planHost(fleetHost{Target: "node01"}, false)
	if r.Status != "no_daemon" {
		t.Fatalf("a host with no socket and no remote probe is planned as no_daemon: %+v", r)
	}
	executeUpgrade(&r, false, restartFlags{typed: sshx.DaemonFlags{ResidentInventory: true}, residentTyped: true})
	if r.Status != "upgraded" {
		t.Fatalf("upgrade: %+v", r)
	}
	if len(saw) != 1 || !saw[0].ResidentInventory {
		t.Errorf("the daemon this starts must get --resident-inventory: %+v", saw)
	}
	if !r.ResidentInventory || len(r.FlagsCarried) != 0 {
		t.Errorf("the result must say it was started with it, typed: %+v", r)
	}
}

func TestUpgradeHasTheResidentInventoryFlag(t *testing.T) {
	cmd := newUpgradeCmd(&upgradeOptions{})
	f := cmd.Flags().Lookup("resident-inventory")
	if f == nil {
		t.Fatal("upgrade has no --resident-inventory flag")
	}
	if f.DefValue != "false" {
		t.Errorf("--resident-inventory defaults to %q, want false", f.DefValue)
	}
	if !strings.Contains(cmd.Long, "the flag is carried over") || !strings.Contains(cmd.Long, "--resident-inventory=false") {
		t.Error("upgrade's help must say that a restart carries the flag over, and how to drop it")
	}
}
