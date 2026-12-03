package daemon

import (
	"errors"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestStockUnit(t *testing.T) {
	for _, u := range []string{"systemd-journald.service", "dbus.service", "getty@tty1.service", "user@1000.service", "ssh.service", "NetworkManager.service"} {
		if !stockUnit(u, "system") {
			t.Errorf("%s should be stock", u)
		}
	}
	for _, u := range []string{"mariadb.service", "kubelet.service", "smbd.service", "rpcbind.service", "gw-broker.service", "libvirtd.service"} {
		if stockUnit(u, "system") {
			t.Errorf("%s is not stock", u)
		}
	}
	if !stockUnit("pipewire.service", "user") || stockUnit("bench-inv-worker.service", "user") {
		t.Error("user-scope stock filter wrong")
	}
}

func TestParseListUnits(t *testing.T) {
	out := "libvirtd.service loaded active running Virtualization daemon\n● logrotate.service loaded failed failed Rotate log files\n\n"
	rows := parseListUnits(out)
	if len(rows) != 2 || rows[0].Unit != "libvirtd.service" || rows[0].Desc != "Virtualization daemon" ||
		rows[1].Unit != "logrotate.service" || rows[1].Active != "failed" {
		t.Errorf("rows = %+v", rows)
	}
}

func TestCollectUnits(t *testing.T) {
	runner := fakeRunner(map[string]resp{
		"systemctl list-units --type=service --state=running": {out: "dbus.service loaded active running D-Bus\n" +
			"mariadb.service loaded active running MariaDB\nuser@1000.service loaded active running User Manager\nuser@1001.service loaded active running UM\n"},
		"systemctl list-units --state=failed":                                         {out: "logrotate.service loaded failed failed Rotate\n"},
		"systemctl --user --machine=alice@ list-units --type=service --state=running": {out: "pipewire.service loaded active running PW\nbench-inv-worker.service loaded active running worker\n"},
		"systemctl --user --machine=alice@ list-units --state=failed":                 {out: ""},
		"systemctl --user --machine=bob@":                                             {err: errors.New("Access denied")},
	})
	names := map[string]string{"1000": "alice", "1001": "bob"}
	inv := &protocol.InventoryInfo{}
	collectUnits(inv, runner, false, false, func(uid string) string { return names[uid] }, nil)

	running, failed := protocol.UnitCounts(inv)
	if running != 2 || failed != 1 {
		t.Errorf("running=%d failed=%d units=%+v", running, failed, inv.Units)
	}
	if inv.UnitsStock != 3 { // dbus + two user@ managers
		t.Errorf("units_stock = %d", inv.UnitsStock)
	}
	var user *protocol.UnitInfo
	for i := range inv.Units {
		if inv.Units[i].Scope == "user" {
			user = &inv.Units[i]
		}
	}
	if user == nil || user.Owner != "alice" || user.Unit != "bench-inv-worker.service" {
		t.Errorf("user unit = %+v", user)
	}
	var bob *protocol.SourceInfo
	for i := range inv.Sources {
		if inv.Sources[i].Area == "units/user-bob" {
			bob = &inv.Sources[i]
		}
	}
	if bob == nil || bob.Status != "denied" {
		t.Errorf("another user's manager without sudo must be denied: %+v", inv.Sources)
	}
}

// Units dispatch on the init: a real init that is not systemd is
// "unsupported" — a blind spot — not an empty, complete answer.
func TestUnitsUnsupportedOnOtherInits(t *testing.T) {
	inv := &protocol.InventoryInfo{OS: &protocol.OSInfo{Init: "openrc"}}
	gatherUnits(inv, false, nil)
	if len(inv.Sources) != 1 || inv.Sources[0].Area != unitsArea || inv.Sources[0].Status != "unsupported" || !strings.Contains(inv.Sources[0].Note, "openrc") {
		t.Fatalf("sources = %+v", inv.Sources)
	}
	protocol.BuildVisibility(inv)
	if inv.Visibility.Complete || !strings.Contains(inv.Visibility.BlindSpots[0], "units: not supported on this machine") {
		t.Errorf("visibility = %+v", inv.Visibility)
	}
}

// Every listed unit gets its enabled state; a named unit is reported once,
// whatever it is doing — the line that proves a fix.
func TestCollectUnitsEnabledAndNamed(t *testing.T) {
	var showCalls [][]string
	runner := func(name string, args ...string) (string, string, error) {
		cmd := name + " " + strings.Join(args, " ")
		switch {
		case strings.HasPrefix(cmd, "systemctl list-units --type=service --state=running"):
			return "dbus.service loaded active running D-Bus\nmariadb.service loaded active running MariaDB\nsshd.service loaded active running OpenSSH\n", "", nil
		case strings.HasPrefix(cmd, "systemctl list-units --state=failed"):
			return "logrotate.service loaded failed failed Rotate\n", "", nil
		case strings.HasPrefix(cmd, "systemctl show"):
			showCalls = append(showCalls, args)
			return systemctlShowFixture + "\nId=sshd.service\nLoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\nDescription=OpenSSH\n", "", nil
		}
		return "", "not found", errors.New("not found")
	}
	named, err := protocol.CleanUnitNames([]string{"metrics-agent", "ghost.service", "sshd.service"})
	if err != nil {
		t.Fatal(err)
	}
	inv := &protocol.InventoryInfo{}
	collectUnits(inv, runner, false, true, func(string) string { return "" }, named)

	by := map[string]protocol.UnitInfo{}
	for _, u := range inv.Units {
		if _, dup := by[u.Unit]; dup {
			t.Errorf("unit %s listed twice: %+v", u.Unit, inv.Units)
		}
		by[u.Unit] = u
	}
	if u := by["mariadb.service"]; u.State != "running" || u.Enabled != "enabled" || u.Named {
		t.Errorf("mariadb = %+v", u)
	}
	if u := by["logrotate.service"]; u.State != "failed" || u.Enabled != "static" {
		t.Errorf("logrotate = %+v", u)
	}
	if u := by["metrics-agent.service"]; u.State != "inactive" || u.Enabled != "disabled" || !u.Named || u.Scope != "system" || u.Sub != "dead" {
		t.Errorf("named inactive unit = %+v", u)
	}
	if u := by["ghost.service"]; u.State != "absent" || u.Enabled != "" || !u.Named {
		t.Errorf("named absent unit = %+v", u)
	}
	// A named unit that is stock and running is a row, not a stock count.
	if u := by["sshd.service"]; u.State != "active" || u.Sub != "running" || u.Enabled != "enabled" || !u.Named {
		t.Errorf("named running stock unit = %+v", u)
	}
	if inv.UnitsStock != 1 {
		t.Errorf("units_stock = %d, want 1 (dbus; sshd is named)", inv.UnitsStock)
	}
	if running, failed := protocol.UnitCounts(inv); running != 2 || failed != 1 {
		t.Errorf("counts running=%d failed=%d (mariadb + the named running sshd; logrotate)", running, failed)
	}
	if len(showCalls) != 1 {
		t.Fatalf("systemctl show ran %d times, want once per manager", len(showCalls))
	}
	args := strings.Join(showCalls[0], " ")
	if !strings.Contains(args, "-p UnitFileState") || !strings.Contains(args, "-- ") || !strings.Contains(args, "metrics-agent.service") {
		t.Errorf("show args = %q", args)
	}
}

// A failed `show` leaves enabled empty and says so; a named unit's state is
// then "unknown" — never "absent", which would be a claim.
func TestCollectUnitsShowFailureIsNotAbsence(t *testing.T) {
	runner := func(name string, args ...string) (string, string, error) {
		cmd := name + " " + strings.Join(args, " ")
		switch {
		case strings.HasPrefix(cmd, "systemctl list-units --type=service"):
			return "mariadb.service loaded active running MariaDB\n", "", nil
		case strings.HasPrefix(cmd, "systemctl list-units --state=failed"):
			return "", "", nil
		}
		return "", "Failed to connect to bus", errors.New("exit status 1")
	}
	inv := &protocol.InventoryInfo{}
	collectUnits(inv, runner, false, true, func(string) string { return "" }, []string{"metrics-agent.service"})
	var named protocol.UnitInfo
	for _, u := range inv.Units {
		if u.Named {
			named = u
		}
	}
	if named.State != "unknown" {
		t.Errorf("named unit after a failed show = %+v", named)
	}
	if s := inv.Sources[0]; s.Status != "ok" || !strings.Contains(s.Note, "enabled state not read") {
		t.Errorf("source = %+v", s)
	}
}
