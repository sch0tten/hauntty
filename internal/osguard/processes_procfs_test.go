//go:build !darwin

package osguard

import "testing"

// The command name is whatever the process chose, parentheses and spaces
// included. The fields after it are counted from the last ")".
func TestParseStat(t *testing.T) {
	const tail = " S 4321 77 66 34816 77 4194304 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 100 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 3 0 0 0 0 0\n"
	for _, comm := range []string{"ssh", "tmux: server", "a) R 1 1 1 (b", "(sd-pam)", ""} {
		p, ok := parseStat(1234, "1234 ("+comm+")"+tail)
		if !ok || p.PID != 1234 || p.Comm != comm || p.PPID != 4321 || p.PGID != 77 || p.SID != 66 || p.Zombie || p.Start != 987654 {
			t.Errorf("comm %q: %+v ok=%v", comm, p, ok)
		}
	}
	if p, ok := parseStat(1234, "1234 (sleep) Z"+tail[2:]); !ok || !p.Zombie || p.SID != 66 {
		t.Errorf("a zombie: %+v ok=%v", p, ok)
	}
	for _, bad := range []string{"", "1234 ssh S 1 1", "1234 (ssh) S 1", "1234 (ssh) S x 77 77 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 5 0", ") ("} {
		if p, ok := parseStat(1, bad); ok {
			t.Errorf("%q parsed as %+v", bad, p)
		}
	}
}
