package daemon

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// `ss -p` prints, for each listening socket, the processes that hold it:
//
//	LISTEN 0 4096 0.0.0.0:22 0.0.0.0:* users:(("sshd",pid=1234,fd=3))
//
// The quoted name is the process's own (15 bytes any local account can set
// to anything), printed as it is and in front of the pid. The census reads
// this text as root and says from it which process, and so which unit,
// holds each port.
//
//	tools/ci/fuzz.sh FuzzParseSS 30s

// fuzzSSAddrs are local addresses as ss prints them, and as the census keys
// them (interface scope and brackets removed, the wildcards collapsed).
var fuzzSSAddrs = []struct{ printed, keyed string }{
	{"0.0.0.0", ""},
	{"*", ""},
	{"[::]", ""},
	{"127.0.0.53%lo", "127.0.0.53"},
	{"192.0.2.7", "192.0.2.7"},
	{"[2001:db8::1]", "2001:db8::1"},
	{"[fe80::1]%eth0", "fe80::1"},
}

// fuzzLastPID is the last "pid=<digits>" of a line, found without the
// parser's regular expression; 0 when there is none that is a pid.
func fuzzLastPID(line string) int {
	last := 0
	for i := 0; i+4 <= len(line); i++ {
		if line[i:i+4] != "pid=" {
			continue
		}
		j := i + 4
		for j < len(line) && line[j] >= '0' && line[j] <= '9' {
			j++
		}
		if j == i+4 {
			continue
		}
		n, err := strconv.Atoi(line[i+4 : j])
		if err != nil || n <= 0 {
			n = 0
		}
		last = n
		i = j - 1
	}
	return last
}

// FuzzParseSS holds two properties.
//
// Built listings: one socket held by two processes with ARBITRARY names (any
// bytes but a newline: `pid=1`, `x",pid=1,fd=3))`, quotes, parentheses,
// spaces), and a second socket of another process on the next line. The
// result is exactly those two sockets, the first attributed to the pid ss
// printed last for it and the second to its own: a name attributes nothing
// to a pid of its choosing, moves no other socket's attribution, and adds no
// socket.
//
// Arbitrary text: no panic, and every attribution is one a listing line
// supports. The port is field 4 of a line that begins with a socket state,
// and the pid is the last one on that same line, a positive number.
func FuzzParseSS(f *testing.F) {
	f.Add("sshd", "sshd", uint32(1234), uint32(1300), uint16(22), uint8(0), false, "")
	f.Add("pid=1", "pid=1", uint32(4242), uint32(4243), uint16(8080), uint8(1), false, "")
	f.Add(`x",pid=1,fd=3))`, `y",pid=2,fd=9)`, uint32(4242), uint32(4243), uint16(8081), uint8(2), true, "")
	f.Add(`a b c d e :1 pid=7`, "UNCONN 0 0 :53", uint32(9), uint32(10), uint16(53), uint8(3), true, "")
	f.Add(`users:(("init",pid=1,fd=1))`, `")),(("`, uint32(77), uint32(78), uint16(443), uint8(5), false, "")
	f.Add("", "", uint32(0), uint32(0), uint16(0), uint8(6), false,
		"LISTEN 0 4096 0.0.0.0:22 0.0.0.0:* users:((\"sshd\",pid=1234,fd=3))\n"+
			"LISTEN 0 4096 [::]:443 [::]:* users:((\"caddy\",pid=987,fd=7))\n"+
			"UNCONN 0 0 127.0.0.53%lo:53 0.0.0.0:* users:((\"systemd-resolve\",pid=800,fd=13))\n"+
			"LISTEN 0 128 0.0.0.0:9999 0.0.0.0:*\n")
	f.Add("", "", uint32(0), uint32(0), uint16(0), uint8(0), false,
		"LISTEN 0 128 0.0.0.0:80 0.0.0.0:* users:((\"a\nLISTEN a b :1 \",pid=4242,fd=3))\n")
	f.Add("", "", uint32(0), uint32(0), uint16(0), uint8(0), false,
		"LISTEN 0 0 x:99999999999999999999 y users:((\"a\",pid=1,fd=1))\nLISTEN 0 0 x:-7 y pid=99999999999999999999\nUNCONN 0 0 :: y pid=0\n")
	f.Add("", "", uint32(0), uint32(0), uint16(0), uint8(0), false, "Netid State Recv-Q Send-Q Local Address:Port Peer Address:Port Process\n\n\x00\n")

	f.Fuzz(func(t *testing.T, name1, name2 string, p1, p2 uint32, port uint16, addrSel uint8, udp bool, raw string) {
		// --- a listing built the way ss builds it
		name1 = strings.ReplaceAll(name1, "\n", "")
		name2 = strings.ReplaceAll(name2, "\n", "")
		pid1, pid2 := 1+int(p1%4194304), 1+int(p2%4194304)
		addr := fuzzSSAddrs[int(addrSel)%len(fuzzSSAddrs)]
		state, proto := "LISTEN", "tcp"
		if udp {
			state, proto = "UNCONN", "udp"
		}
		otherPort := 22
		if int(port) == otherPort {
			otherPort = 23
		}
		listing := fmt.Sprintf("%s 0 4096 %s:%d 0.0.0.0:* users:((\"%s\",pid=%d,fd=3),(\"%s\",pid=%d,fd=4))\n", state, addr.printed, port, name1, pid1, name2, pid2) +
			fmt.Sprintf("%s 0 128 192.0.2.9:%d 0.0.0.0:* users:((\"sshd\",pid=1234,fd=3))\n", state, otherPort)
		want := map[string]int{
			ssKey(proto, addr.keyed, int(port)):  pid2,
			ssKey(proto, "", int(port)):          pid2,
			ssKey(proto, "192.0.2.9", otherPort): 1234,
			ssKey(proto, "", otherPort):          1234,
		}
		if got := parseSSListeners(listing); !reflect.DeepEqual(got, want) {
			t.Fatalf("listing %q\n got  %v\n want %v", listing, got, want)
		}

		// --- arbitrary text
		lines := strings.Split(raw, "\n")
		for key, pid := range parseSSListeners(raw) {
			if pid <= 0 {
				t.Fatalf("%q is attributed to pid %d", key, pid)
			}
			part := strings.Split(key, "/")
			if len(part) < 3 || (part[0] != "tcp" && part[0] != "udp") {
				t.Fatalf("key %q is not proto/addr/port", key)
			}
			wantState := map[string]string{"tcp": "LISTEN", "udp": "UNCONN"}[part[0]]
			portStr := part[len(part)-1]
			supported := false
			for _, line := range lines {
				fl := strings.Fields(line)
				if len(fl) < 5 || fl[0] != wantState {
					continue
				}
				i := strings.LastIndexByte(fl[3], ':')
				if i < 0 {
					continue
				}
				if n, err := strconv.Atoi(fl[3][i+1:]); err != nil || strconv.Itoa(n) != portStr {
					continue
				}
				if fuzzLastPID(line) == pid {
					supported = true
					break
				}
			}
			if !supported {
				t.Fatalf("%q -> pid %d is supported by no listing line of %q", key, pid, raw)
			}
		}
	})
}
