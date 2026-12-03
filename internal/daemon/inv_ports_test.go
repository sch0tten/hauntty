package daemon

import "testing"

// Rows captured from a macOS 27 host. Process names contain
// spaces and are truncated by netstat; connected UDP and non-LISTEN TCP must
// be dropped; wildcards are spelled the procfs way.
func TestParseNetstatListeners(t *testing.T) {
	out := `Active Internet connections (including servers)
Proto Recv-Q Send-Q  Local Address          Foreign Address        (state)          rxbytes      txbytes  rhiwat  shiwat          process:pid    state  options           gencnt    flags   flags1 usecnt rtncnt fltrs
tcp4       0      0  127.0.0.1.30001        *.*                    LISTEN                 0            0  131072  131072       python3.12:11760  00000 00000006 000000000000eb87 00000000 00000800      1      0 000000
tcp6       0      0  *.22                   *.*                    LISTEN                 0            0  131072  131072          launchd:1      00180 00000006 000000000000d712 00000000 00000800      1      0 000000
tcp4       0      0  198.51.100.15.22       198.51.100.11.51234    ESTABLISHED         1000         2000  131072  131072             sshd:900    00102 00000000 000000000000aaaa 00000000 00000800      1      0 000000
udp4       0      0  198.51.100.15.65306    203.0.113.10.443                         22430         4982 1048576   29040    Daemon Helper:839    00102 00000000 000000000000edca 00000000 04200900      1      0 000002
udp46      0      0  *.5353                 *.*                                        5940           60  786896    9216 Google Chrome He:955    00100 00000204 000000000000d58a 00000000 00000800      1      0 000002
`
	got := parseNetstatListeners(out)
	want := []struct {
		proto, addr, comm string
		port, pid         int
	}{
		{"tcp", "127.0.0.1", "python3.12", 30001, 11760},
		{"tcp6", "::", "launchd", 22, 1},
		{"udp6", "::", "Google Chrome He", 5353, 955},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Proto != w.proto || g.Addr != w.addr || g.Comm != w.comm || g.Port != w.port || g.PID != w.pid {
			t.Errorf("row %d = %+v, want %+v", i, g, w)
		}
	}
}

func TestNetstatSocketRowsZeroWhenWithheld(t *testing.T) {
	// What netstat prints when macOS withholds the pcblist: headers only.
	withheld := "Active Internet connections (including servers)\nProto Recv-Q Send-Q  Local Address          Foreign Address        (state)\n"
	if n := netstatSocketRows(withheld); n != 0 {
		t.Fatalf("header-only output counted %d rows", n)
	}
}

func TestParseLsofListeners(t *testing.T) {
	out := "p660\ncreplicatord\nu501\nf8\ntIPv6\nPUDP\nn*:62689\n" +
		"p656\ncidentityservicesd\nu501\nf8\ntIPv4\nPUDP\nn*:*\n" +
		"p691\ncKeyVault\nu501\nf51\ntIPv4\nPTCP\nn127.0.0.1:39127\n" +
		"p839\ncDaemon Helper\nu501\nf9\ntIPv4\nPUDP\nn198.51.100.15:65306->203.0.113.10:443\n" +
		"p700\ncnode\nu501\nf20\ntIPv6\nPTCP\nn[::1]:52485\n"
	got := parseLsofListeners(out)
	want := []struct {
		proto, addr, comm string
		port, pid         int
	}{
		{"udp6", "::", "replicatord", 62689, 660},
		{"tcp", "127.0.0.1", "KeyVault", 39127, 691},
		{"tcp6", "::1", "node", 52485, 700},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Proto != w.proto || g.Addr != w.addr || g.Comm != w.comm || g.Port != w.port || g.PID != w.pid || g.UID != 501 {
			t.Errorf("row %d = %+v, want %+v", i, g, w)
		}
	}
}
