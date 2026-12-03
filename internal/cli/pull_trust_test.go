package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPullDestinationComesFromTheRequest(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		remote, local, want string
		wantErr             bool
	}{
		{"/etc/app.conf", "", "app.conf", false},
		{"logs/app.log", "", "app.log", false},
		{"/etc/app.conf", "copy.conf", "copy.conf", false},
		{"/etc/app.conf", dir, filepath.Join(dir, "app.conf"), false},
		{"/", "", "", true},
		{".", "", "", true},
		{"..", "", "", true},
		{"/etc/..", dir, "", true},
	}
	for _, c := range cases {
		got, err := pullDestination(c.remote, c.local)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("pullDestination(%q, %q) = %q, %v; want %q, err=%v", c.remote, c.local, got, err, c.want, c.wantErr)
		}
	}
}

func TestPullModeKeepsPermissionBitsOnly(t *testing.T) {
	for reported, want := range map[uint32]os.FileMode{
		0:                             0o644,
		0o600:                         0o600,
		0o755:                         0o755,
		0o4755:                        0o755, // unix setuid bit as a bare number
		uint32(os.ModeSetuid) | 0o755: 0o755,
		uint32(os.ModeSetgid) | 0o700: 0o700,
		uint32(os.ModeSticky) | 0o777: 0o777,
		0xffffffff:                    0o777,
	} {
		if got := pullMode(reported); got != want {
			t.Errorf("pullMode(%#o) = %#o, want %#o", reported, got, want)
		}
	}
}
