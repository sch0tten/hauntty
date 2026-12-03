//go:build !darwin

package osguard

import "testing"

// The real user ID is the first of the four on the "Uid:" line.
func TestParseStatusUID(t *testing.T) {
	const head = "Name:\tssh\nUmask:\t0022\nState:\tS (sleeping)\nTgid:\t42\nPid:\t42\nPPid:\t1\n"
	for _, c := range []struct {
		status string
		uid    int
		ok     bool
	}{
		{head + "Uid:\t1000\t1000\t1000\t1000\nGid:\t1000\t1000\t1000\t1000\n", 1000, true},
		{head + "Uid:\t990\t0\t0\t0\n", 990, true}, // the real one, not the effective one
		{head + "Uid:\t0\t0\t0\t0\n", 0, true},
		{head + "Gid:\t1000\t1000\t1000\t1000\n", 0, false},
		{head + "Uid:\n", 0, false},
		{head + "Uid:\tx\t1\t1\t1\n", 0, false},
		{head + "Uid:\t-1\t1\t1\t1\n", 0, false},
		{"", 0, false},
	} {
		if uid, ok := parseStatusUID(c.status); uid != c.uid || ok != c.ok {
			t.Errorf("%q: %d, %v; want %d, %v", c.status, uid, ok, c.uid, c.ok)
		}
	}
}
