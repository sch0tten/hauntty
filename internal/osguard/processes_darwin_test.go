//go:build darwin

package osguard

import (
	"encoding/binary"
	"reflect"
	"testing"
)

// procargs2 builds the buffer the kernel returns: argc, the executable's
// path, padding, the arguments, then the environment.
func procargs2(argc uint32, exe string, pad int, rest ...string) []byte {
	buf := binary.LittleEndian.AppendUint32(nil, argc)
	buf = append(buf, exe...)
	buf = append(buf, make([]byte, pad)...)
	for _, s := range rest {
		buf = append(buf, s...)
		buf = append(buf, 0)
	}
	return buf
}

// The arguments are what a forwarder is recognised by. Only argc strings
// are arguments: the environment follows them in the same buffer, and a
// variable that mentions a socket path must not make a process a forwarder.
func TestParseProcArgs2(t *testing.T) {
	const sock = "/tmp/ht1/s/hauntty-11aa22bb.sock"
	cases := []struct {
		name string
		buf  []byte
		want []string
	}{
		{"arguments, then environment", procargs2(3, "/usr/bin/ssh", 4, "ssh", "-L", sock+":"+sock, "LAST="+sock, "HOME=/Users/ops"), []string{"ssh", "-L", sock + ":" + sock}},
		{"the path only in the environment", procargs2(2, "/usr/bin/ssh", 1, "ssh", "node01", "SSH_AUTH_SOCK="+sock), []string{"ssh", "node01"}},
		{"argc larger than what is there", procargs2(9, "/usr/bin/ssh", 2, "ssh", "node01"), []string{"ssh", "node01"}},
		{"last argument not terminated", append(procargs2(2, "/usr/bin/ssh", 1, "ssh"), "node01"...), []string{"ssh", "node01"}},
		{"no arguments", procargs2(0, "/usr/bin/ssh", 3, "HOME=/Users/ops"), nil},
		{"nothing after the path", procargs2(2, "/usr/bin/ssh", 5), nil},
		{"path not terminated", procargs2(2, "/usr/bin/ssh", 0), nil},
		{"shorter than argc", []byte{1, 0}, nil},
		{"empty", nil, nil},
	}
	for _, c := range cases {
		if got := parseProcArgs2(c.buf); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
