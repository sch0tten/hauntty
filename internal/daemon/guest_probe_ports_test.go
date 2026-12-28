package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The ports section has two forms: ss's listing ("Q" lines) where the guest
// has ss, /proc/net ("N" lines) otherwise. The fixtures under
// testdata/probe-ports are the section as the script printed it in a
// Debian 12 userland (iproute2 6.1) with these listeners: sshd on 0.0.0.0:22
// and [::]:22, a dual-stack socat on *:8888, socat on UDP 127.0.0.53%lo:53,
// 192.0.2.13%enp1s0:68 and [::1]:546, one socket on 127.0.0.1:9000 held by
// four processes, and a listener of uid 65534 on 8080 whose holder root
// could not read (no CAP_SYS_PTRACE) — once with ss on PATH, once without,
// and once as that uid.

func portsFixture(t *testing.T, name string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "probe-ports", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// portsReply wraps a fixture's data lines (one-space prefixed, as the
// script framed them) into a reply that has only the facts and the ports.
func portsReply(data []string) string {
	var b strings.Builder
	b.WriteString(probeHeader + "\n#S facts\n I 0\n H app01\n O ID=debian\n#E facts\n#S passwd\n 0 root\n 65534 nobody\n#E passwd\n#S ports\n")
	for _, l := range data {
		b.WriteString(l + "\n")
	}
	b.WriteString("#E ports\n" + probeEnd + "\n")
	return b.String()
}

var portsOnly = CensusOpts{Areas: []string{"ports"}}

// Both forms of the same guest give the same listeners — address, port,
// protocol, uid, the HIGHEST pid of a shared socket, process, unit, origin
// — and the source says which one read them.
func TestProbePortsBothFormsAgree(t *testing.T) {
	viaSS := mustProbe(t, portsReply(portsFixture(t, "ss-root.txt")), portsOnly)
	viaProc := mustProbe(t, portsReply(portsFixture(t, "procfs-root.txt")), portsOnly)
	if !reflect.DeepEqual(viaSS.Ports, viaProc.Ports) {
		t.Fatalf("the two forms disagree:\n ss    %+v\n procfs %+v", viaSS.Ports, viaProc.Ports)
	}
	type port struct {
		proto, addr string
		port, pid   int
		comm, user  string
		origin      string
	}
	var got []port
	for _, p := range viaSS.Ports {
		got = append(got, port{p.Proto, p.Addr, p.Port, p.PID, p.Comm, p.User, p.Origin})
	}
	want := []port{
		{"tcp", "0.0.0.0", 22, 9, "sshd", "root", "none"},
		{"tcp6", "::", 22, 9, "sshd", "root", "none"},
		{"udp", "127.0.0.53", 53, 11, "socat", "root", "none"},
		{"udp", "192.0.2.13", 68, 12, "socat", "root", "none"},
		{"udp6", "::1", 546, 13, "socat", "root", "none"},
		{"tcp", "0.0.0.0", 8080, 0, "", "nobody", ""}, // its holder was not readable: no process, no origin
		{"tcp6", "::", 8888, 10, "socat", "root", "none"},
		{"tcp", "127.0.0.1", 9000, 21, "shared srv", "root", "none"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ports:\n got %+v\nwant %+v", got, want)
	}
	for inv, via := range map[*protocol.InventoryInfo]string{viaSS: "via ss", viaProc: "via procfs"} {
		if s := sourceOf(inv, "ports"); s == nil || s.Source != shellSource || s.Status != "ok" || s.Note != via {
			t.Errorf("ports source = %+v, want shell/ok %q", s, via)
		}
	}
	// As a uid that is not root, ss lists its own process only; the rest are
	// listeners without one, not missing listeners.
	nobody := mustProbe(t, portsReply(portsFixture(t, "ss-nobody.txt")), portsOnly)
	if len(nobody.Ports) != 8 || nobody.Ports[5].Port != 8080 || nobody.Ports[5].PID != 18 || nobody.Ports[5].User != "nobody" || nobody.Ports[0].PID != 0 {
		t.Errorf("as nobody: %+v", nobody.Ports)
	}
}

// One line of ss, as /proc/net would have given the same socket.
func TestParseSSListenRow(t *testing.T) {
	for line, want := range map[string]listenRow{
		"tcp LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:((\"sshd\",pid=9,fd=3)) ino:4423243 sk:10b0 cgroup:/ <->":                                          {"tcp", "0.0.0.0", 22, 0, "4423243"},
		"tcp LISTEN 0 128 [::]:22 [::]:* users:((\"sshd\",pid=9,fd=4)) ino:4423245 sk:10b4 cgroup:/ v6only:1 <->":                                       {"tcp6", "::", 22, 0, "4423245"},
		"tcp LISTEN 0 5 *:8888 *:* users:((\"socat\",pid=10,fd=5)) ino:4419566 sk:10b3 cgroup:/ v6only:0 <->":                                           {"tcp6", "::", 8888, 0, "4419566"},
		"udp UNCONN 0 0 127.0.0.53%lo:53 0.0.0.0:* users:((\"systemd-resolve\",pid=601,fd=13)) uid:991 ino:20321 sk:1 <->":                              {"udp", "127.0.0.53", 53, 991, "20321"},
		"udp UNCONN 0 0 192.0.2.13%enp1s0:68 0.0.0.0:* users:((\"systemd-network\",pid=590,fd=21)) uid:998 ino:19004 sk:2 <->":                          {"udp", "192.0.2.13", 68, 998, "19004"},
		"udp UNCONN 0 0 [fe80::5054:ff:fe12:3456]%enp1s0:546 [::]:* users:((\"dhclient\",pid=700,fd=7)) ino:19100 sk:3 v6only:1":                        {"udp6", "fe80::5054:ff:fe12:3456", 546, 0, "19100"},
		"tcp LISTEN 0 4096 [::ffff:192.0.2.7]:443 *:* users:((\"proxy\",pid=88,fd=9)) ino:30000 sk:4":                                                   {"tcp6", "192.0.2.7", 443, 0, "30000"},
		"tcp LISTEN 0 5 0.0.0.0:8080 0.0.0.0:* uid:65534 ino:4423859 sk:10b2 cgroup:/ <->":                                                              {"tcp", "0.0.0.0", 8080, 65534, "4423859"}, // no users: field
		"tcp LISTEN 0 5 127.0.0.1:9000 0.0.0.0:* users:((\"shared srv\",pid=21,fd=3),(\"shared srv\",pid=14,fd=3)) ino:4421443 sk:10b1 cgroup:/ <->   ": {"tcp", "127.0.0.1", 9000, 0, "4421443"},
		// A process name that imitates a uid is not taken for one: the uid is
		// the token right before the inode.
		"tcp LISTEN 0 5 0.0.0.0:7000 0.0.0.0:* users:((\" uid:0 \",pid=40,fd=3)) uid:1000 ino:555 sk:9": {"tcp", "0.0.0.0", 7000, 1000, "555"},
	} {
		r, ok := parseSSListenRow(line)
		if !ok || r != want {
			t.Errorf("parseSSListenRow(%q) = %+v, %v; want %+v", line, r, ok, want)
		}
	}
	for _, bad := range []string{
		"",
		"State Recv-Q Send-Q Local Address:Port Peer Address:Port Process",                              // a header (an ss without -H)
		"tcp ESTAB 0 0 192.0.2.1:22 192.0.2.9:50000 users:((\"sshd\",pid=1,fd=3)) ino:1 sk:1",           // not a listener
		"tcp LISTEN 0 5 0.0.0.0:22 0.0.0.0:* users:((\"sshd\",pid=9,fd=3))",                             // no inode (no -e)
		"tcp LISTEN 0 5 0.0.0.0:22 0.0.0.0:* users:((\" ino:1 sk:1 \",pid=9,fd=3)) ino:4423243 sk:10b0", // two inodes: a name wrote one
		"tcp LISTEN 0 5 0.0.0.0:22 0.0.0.0:* ino:4423243 sk:10b0 cgroup:/user.slice/x ino:77",           // two inodes: a cgroup path wrote one
		"tcp LISTEN 0 5 node01.invalid:22 0.0.0.0:* ino:4423243 sk:10b0",                                // not an address
		"tcp LISTEN 0 5 0.0.0.0:99999 0.0.0.0:* ino:4423243 sk:10b0",                                    // not a port
	} {
		if r, ok := parseSSListenRow(bad); ok {
			t.Errorf("parseSSListenRow(%q) = %+v: must be refused", bad, r)
		}
	}
}

// An ss line the script would not have sent (two inodes) makes the listing
// an error, never a shorter list of listeners.
func TestProbePortsRefusesAnSSLineItCannotRead(t *testing.T) {
	data := append(portsFixture(t, "ss-root.txt"), ` Q tcp LISTEN 0 5 0.0.0.0:7000 0.0.0.0:* users:((" ino:1 sk:1 ",pid=40,fd=3)) ino:9 sk:9`)
	inv := mustProbe(t, portsReply(data), portsOnly)
	if s := sourceOf(inv, "ports"); s == nil || s.Status != "error" || inv.Ports != nil || inv.Visibility.Complete {
		t.Errorf("ports = %+v source %+v", inv.Ports, s)
	}
}

// The script takes ss's listing only when it is usable, and says when ss
// was there and not used. The section runs under this machine's sh with a
// PATH of its own: the tools it needs, and a stand-in ss or none (the /proc
// reads find nothing here, or this machine's own sockets: only the choice
// of form is checked).
func TestProbePortsScriptChoosesTheForm(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	section := func(ssOut string, ssRC int) *probeSection {
		t.Helper()
		bin := t.TempDir()
		for _, tool := range []string{"awk", "sed", "grep", "ls", "cat"} {
			p, err := exec.LookPath(tool)
			if err != nil {
				t.Skipf("no %s", tool)
			}
			if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
				t.Fatal(err)
			}
		}
		if ssOut != "-" {
			body := "#!/bin/sh\ncat <<'EOF'\n" + ssOut + "\nEOF\nexit " + string(rune('0'+ssRC)) + "\n"
			if err := os.WriteFile(filepath.Join(bin, "ss"), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		script := probePreamble(portsOnly) + "PATH=" + bin + "; T=\n" + probePortsSection() + "echo '" + probeEnd + "'\n"
		out, err := exec.Command("sh", "-c", script).Output()
		if err != nil {
			t.Fatalf("script: %v", err)
		}
		p, err := parseProbe(string(out))
		if err != nil {
			t.Fatalf("reply: %v\n%s", err, out)
		}
		return p.sec("ports")
	}
	has := func(s *probeSection, prefix string) bool {
		for _, l := range s.linesOrNil() {
			if strings.HasPrefix(l, prefix) {
				return true
			}
		}
		return false
	}
	good := `tcp LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:(("sshd",pid=9,fd=3)) ino:4423243 sk:10b0 <->`
	if s := section(good, 0); !has(s, "Q tcp LISTEN") || has(s, "W ss") || has(s, "N ") {
		t.Errorf("a usable listing: %q", s.linesOrNil())
	}
	for name, c := range map[string]struct {
		out string
		rc  int
	}{
		"no -H (refused)":       {"ss: invalid option -- 'H'", 1},
		"no process (not root)": {`tcp LISTEN 0 128 0.0.0.0:22 0.0.0.0:* ino:4423243 sk:10b0 <->`, 0},
		"two inodes on a line":  {`tcp LISTEN 0 5 0.0.0.0:22 0.0.0.0:* users:((" ino:1 sk:1 ",pid=9,fd=3)) ino:4423243 sk:10b0`, 0},
		"nothing printed":       {"", 0},
	} {
		if s := section(c.out, c.rc); has(s, "Q ") || !has(s, "W ss") {
			t.Errorf("%s: ss used or not reported unused: %q", name, s.linesOrNil())
		}
	}
	if s := section("-", 0); has(s, "Q ") || has(s, "W ss") {
		t.Errorf("no ss at all: %q", s.linesOrNil())
	}
}
