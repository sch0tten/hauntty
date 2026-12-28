package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// Physical NICs only (a device behind them), lowercased, sorted; the UUID
// only when it can be read and looks like one.
func TestHardwareIdentity(t *testing.T) {
	sys := t.TempDir()
	nic := func(name, mac string, physical bool) {
		d := filepath.Join(sys, "class", "net", name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(d, "address"), []byte(mac+"\n"), 0o644)
		if physical {
			os.MkdirAll(filepath.Join(d, "device"), 0o755)
		}
	}
	nic("eno2", "02:00:00:00:00:02", true)
	nic("eno1", "02:00:00:00:00:0A", true)
	nic("bond0", "02:00:00:00:00:0a", false)
	nic("veth1", "02:00:00:00:00:99", false)
	nic("lo", "00:00:00:00:00:00", true)
	nic("ib0", "80:00:00:00:fe:80:00:00:00:00:00:00:00:00:00:00:00:00:00:01", true)
	macs, uuid := hardwareIdentity(sys)
	if want := []string{"02:00:00:00:00:02", "02:00:00:00:00:0a"}; !reflect.DeepEqual(macs, want) || uuid != "" {
		t.Fatalf("macs = %v uuid = %q, want %v and no uuid", macs, uuid, want)
	}
	d := filepath.Join(sys, "class", "dmi", "id")
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "product_uuid"), []byte("22BB33CC-0000-4000-8000-000000000002\n"), 0o400)
	if _, uuid := hardwareIdentity(sys); uuid != "22bb33cc-0000-4000-8000-000000000002" {
		t.Errorf("uuid = %q", uuid)
	}
	os.Chmod(filepath.Join(d, "product_uuid"), 0o600)
	if err := os.WriteFile(filepath.Join(d, "product_uuid"), []byte("Not Settable\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if _, uuid := hardwareIdentity(sys); uuid != "" {
		t.Errorf("a placeholder became a uuid: %q", uuid)
	}
}
