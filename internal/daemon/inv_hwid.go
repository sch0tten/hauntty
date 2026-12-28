package daemon

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// hardwareIdentity is what ties this machine to the server a BMC describes
// (ADR-0016, decision 9): the MAC addresses of its physical NICs, which any
// account may read and a BMC reports as the host's, and the SMBIOS system
// UUID where it is readable (mode 0400 root on Linux: only a daemon running
// as root reads it). sys is the sysfs root ("/sys"); a test passes a
// directory of its own. Nothing is run and nothing is written.
func hardwareIdentity(sys string) (macs []string, uuid string) {
	ifs, _ := os.ReadDir(filepath.Join(sys, "class", "net"))
	seen := map[string]bool{}
	for _, e := range ifs {
		dir := filepath.Join(sys, "class", "net", e.Name())
		// A physical NIC has a device behind it; a bridge, a veth, a tunnel
		// or a bond does not.
		if _, err := os.Stat(filepath.Join(dir, "device")); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, "address"))
		if err != nil {
			continue
		}
		mac := strings.ToLower(strings.TrimSpace(string(b)))
		if !isMAC(mac) || mac == "00:00:00:00:00:00" || seen[mac] {
			continue
		}
		seen[mac] = true
		macs = append(macs, mac)
	}
	sort.Strings(macs)
	if b, err := os.ReadFile(filepath.Join(sys, "class", "dmi", "id", "product_uuid")); err == nil {
		u := strings.ToLower(strings.TrimSpace(string(b)))
		if len(u) == 36 && strings.Count(u, "-") == 4 {
			uuid = u
		}
	}
	return macs, uuid
}

// isMAC says whether s is six colon-separated pairs of hex digits.
func isMAC(s string) bool {
	if len(s) != 17 {
		return false
	}
	for i, c := range s {
		if i%3 == 2 {
			if c != ':' {
				return false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
