package daemon

import "testing"

// The process name in ss output is chosen by the process: any local user can
// set it (prctl, or the name of the binary), and ss prints it as it is,
// before the pid. The parser took the first "pid=" on the line, so a
// listener whose process was NAMED `pid=1` was attributed to pid 1, and the
// census then read that pid's name and unit: an unprivileged user's port
// reported as held by init or sshd.
func TestParseSSListenersProcessNameCannotChooseThePID(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
		key  string
		want int // 0 = the line maps nothing
	}{
		{"a name that is a pid field",
			`LISTEN 0 128 0.0.0.0:8080 0.0.0.0:* users:(("pid=1",pid=4242,fd=3))`, ssKey("tcp", "", 8080), 4242},
		{"a name that forges a whole leading entry",
			`LISTEN 0 128 0.0.0.0:8081 0.0.0.0:* users:(("x",pid=1,fd=3))",pid=4243,fd=3))`, ssKey("tcp", "", 8081), 4243},
		{"a name with spaces and a pid field",
			`UNCONN 0 0 127.0.0.1:5353 0.0.0.0:* users:(("a b pid=1 c",pid=4244,fd=9))`, ssKey("udp", "127.0.0.1", 5353), 4244},
		{"several holders: the last one ss lists",
			`LISTEN 0 511 0.0.0.0:80 0.0.0.0:* users:(("nginx",pid=701,fd=6),("nginx",pid=700,fd=6))`, ssKey("tcp", "", 80), 700},
		{"a pid too large to be one is no attribution",
			`LISTEN 0 128 0.0.0.0:8082 0.0.0.0:* users:(("x",pid=99999999999999999999,fd=3))`, ssKey("tcp", "", 8082), 0},
		{"pid 0 is no attribution",
			`LISTEN 0 128 0.0.0.0:8083 0.0.0.0:* users:(("x",pid=0,fd=3))`, ssKey("tcp", "", 8083), 0},
	} {
		got, ok := parseSSListeners(tc.line)[tc.key]
		if tc.want == 0 {
			if ok {
				t.Errorf("%s: mapped to pid %d, want no attribution", tc.name, got)
			}
			continue
		}
		if got != tc.want {
			t.Errorf("%s: attributed to pid %d, want %d (the pid ss printed)", tc.name, got, tc.want)
		}
	}
}

// A process name can also carry a newline, which splits ss's line in two.
// The second half must not read as a listing line of its own: only a line
// that begins with a socket state is one. Here the name is "x\n0 0 0 :22 0"
// and the process listens on 8080: nothing may be said about port 22.
func TestParseSSListenersIgnoresALineThatIsNotAListing(t *testing.T) {
	out := "LISTEN 0 128 0.0.0.0:8080 0.0.0.0:* users:((\"x\n0 0 0 :22 0\",pid=4242,fd=3))\n" +
		"LISTEN 0 4096 0.0.0.0:22 0.0.0.0:* users:((\"sshd\",pid=1234,fd=3))\n"
	m := parseSSListeners(out)
	if got := m[ssKey("tcp", "", 22)]; got != 1234 {
		t.Errorf("port 22 attributed to pid %d, want 1234 (sshd)", got)
	}
	for k, pid := range parseSSListeners("0 0 0 :22 0\",pid=4242,fd=3))\n") {
		t.Errorf("a line with no socket state mapped %s to pid %d", k, pid)
	}
}
