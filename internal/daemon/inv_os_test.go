package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// osFixture builds a root filesystem with the given files ("" content = an
// empty file; a trailing "/" = a directory; "->target" = a symlink).
func osFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, content := range files {
		full := filepath.Join(root, p)
		if strings.HasSuffix(p, "/") {
			if err := os.MkdirAll(full, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if target, ok := strings.CutPrefix(content, "->"); ok {
			if err := os.Symlink(target, full); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const ubuntuOSRelease = `PRETTY_NAME="Ubuntu 24.04.1 LTS"
NAME="Ubuntu"
VERSION_ID="24.04"
VERSION="24.04.1 LTS (Noble Numbat)"
ID=ubuntu
ID_LIKE=debian
`

func TestDetectOSFromFixtures(t *testing.T) {
	never := func(string) bool { return false }
	for _, tt := range []struct {
		name  string
		files map[string]string
		have  func(string) bool
		want  protocol.OSInfo
	}{
		{
			name: "ubuntu cloud image",
			files: map[string]string{
				"etc/os-release": ubuntuOSRelease, "run/systemd/system/": "", "proc/1/comm": "systemd\n",
				"proc/sys/kernel/osrelease": "6.8.0-88-generic\n", "var/lib/dpkg/status": "",
			},
			want: protocol.OSInfo{ID: "ubuntu", VersionID: "24.04", Pretty: "Ubuntu 24.04.1 LTS", Kernel: "6.8.0-88-generic", Init: "systemd", Pkg: "dpkg"},
		},
		{
			name: "rocky, os-release only under /usr/lib, rpm db in sysimage",
			files: map[string]string{
				"usr/lib/os-release":  "ID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\nVERSION_ID=\"9.4\"\nPRETTY_NAME='Rocky Linux 9.4 (Blue Onyx)'\n",
				"run/systemd/system/": "", "usr/lib/sysimage/rpm/": "",
			},
			want: protocol.OSInfo{ID: "rocky", VersionID: "9.4", Pretty: "Rocky Linux 9.4 (Blue Onyx)", Init: "systemd", Pkg: "rpm"},
		},
		{
			name: "alpine: busybox init beside openrc",
			files: map[string]string{
				"etc/os-release": "ID=alpine\nVERSION_ID=3.20.3\nPRETTY_NAME=\"Alpine Linux v3.20\"\n",
				"proc/1/comm":    "init\n", "sbin/openrc": "", "sbin/init": "->/bin/busybox", "lib/apk/db/installed": "",
			},
			want: protocol.OSInfo{ID: "alpine", VersionID: "3.20.3", Pretty: "Alpine Linux v3.20", Init: "openrc", Pkg: "apk"},
		},
		{
			name:  "busybox init, no openrc, no package manager",
			files: map[string]string{"proc/1/comm": "init\n", "sbin/init": "->../bin/busybox", "etc/os-release": "ID=buildroot\n"},
			want:  protocol.OSInfo{ID: "buildroot", Init: "busybox", Pkg: ""},
		},
		{
			name:  "sysvinit",
			files: map[string]string{"proc/1/comm": "init\n", "etc/inittab": "id:2:initdefault:\n", "etc/os-release": "ID=devuan\nID_LIKE=debian\n", "var/lib/dpkg/status": ""},
			want:  protocol.OSInfo{ID: "devuan", Init: "sysvinit", Pkg: "dpkg"},
		},
		{
			name:  "arch",
			files: map[string]string{"etc/os-release": "ID=arch\nPRETTY_NAME=\"Arch Linux\"\n", "run/systemd/system/": "", "var/lib/pacman/local/": ""},
			want:  protocol.OSInfo{ID: "arch", Pretty: "Arch Linux", Init: "systemd", Pkg: "pacman"},
		},
		{
			name: "debian with the rpm tool installed is still dpkg's",
			files: map[string]string{"etc/os-release": "ID=debian\nVERSION_ID=\"12\"\n", "run/systemd/system/": "",
				"var/lib/rpm/": "", "var/lib/dpkg/status": ""},
			want: protocol.OSInfo{ID: "debian", VersionID: "12", Init: "systemd", Pkg: "dpkg"},
		},
		{
			name:  "a container whose pid 1 is the workload",
			files: map[string]string{"proc/1/comm": "python3\n", "etc/os-release": "ID=debian\n"},
			want:  protocol.OSInfo{ID: "debian", Init: "unknown", Pkg: ""},
		},
		{
			name:  "no database at a known path: the binary on PATH decides",
			files: map[string]string{"etc/os-release": "ID=weird\n", "run/systemd/system/": ""},
			have:  func(bin string) bool { return bin == "rpm" },
			want:  protocol.OSInfo{ID: "weird", Init: "systemd", Pkg: "rpm"},
		},
		{
			name: "macos",
			files: map[string]string{"sbin/launchd": "", "System/Library/CoreServices/SystemVersion.plist": `<plist><dict>
	<key>ProductName</key>
	<string>macOS</string>
	<key>ProductVersion</key>
	<string>27.0</string>
</dict></plist>`},
			want: protocol.OSInfo{ID: "macos", VersionID: "27.0", Pretty: "macOS 27.0", Init: "launchd", Pkg: ""},
		},
	} {
		have := tt.have
		if have == nil {
			have = never
		}
		got := detectOS(osFixture(t, tt.files), have)
		if *got != tt.want {
			t.Errorf("%s:\n got %+v\nwant %+v", tt.name, *got, tt.want)
		}
	}
}

// On the machine itself the facts are filled and nothing is executed to get
// them (detectOS takes no runner at all).
func TestMachineFactsHere(t *testing.T) {
	o := machineFacts()
	if o.Kernel == "" || o.Arch == "" || o.Init == "" {
		t.Errorf("machine facts of this machine = %+v", o)
	}
}
