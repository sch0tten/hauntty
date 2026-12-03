package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The tables as a kernel prints them: a header, one row per socket, the
// address as 32-bit words in host byte order, the state in hex.
const (
	procNetTCPFixture = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:0277 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 31337 1 0000000000000000 100 0 0 10 0
   1: 00000000:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 22001 1 0000000000000000 100 0 0 10 0
   2: 0B00000A:0016 0200000A:C350 01 00000000:00000000 02:000A7B8C 00000000     0        0 22002 4 0000000000000000 20 4 30 10 -1
`
	procNetTCP6Fixture = `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:0016 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 22003 1 0000000000000000 100 0 0 10 0
   1: 00000000000000000000000001000000:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 40404 1 0000000000000000 100 0 0 10 0
`
	procNetUDPFixture = `   sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops
  323: 3500007F:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000   101        0 5353 2 0000000000000000 0
  411: 0B00000A:0044 0100000A:0043 01 00000000:00000000 00:00000000 00000000     0        0 6868 2 0000000000000000 0
`
)

func TestParseProcNetTableKeepsTheListeningRows(t *testing.T) {
	got := parseProcNetTable(strings.NewReader(procNetTCPFixture), "tcp", procNetTCPListen)
	want := []procNetListener{
		{proto: "tcp", addr: "127.0.0.1", port: 631, uid: 0, inode: 31337},
		{proto: "tcp", addr: "0.0.0.0", port: 22, uid: 0, inode: 22001},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("tcp rows = %+v\n     want %+v", got, want)
	}

	got = parseProcNetTable(strings.NewReader(procNetTCP6Fixture), "tcp6", procNetTCPListen)
	want = []procNetListener{
		{proto: "tcp6", addr: "::", port: 22, uid: 0, inode: 22003},
		{proto: "tcp6", addr: "::1", port: 8080, uid: 1000, inode: 40404},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("tcp6 rows = %+v\n      want %+v", got, want)
	}

	// A connected UDP socket is not a listener; a bound one is.
	got = parseProcNetTable(strings.NewReader(procNetUDPFixture), "udp", procNetUDPBound)
	want = []procNetListener{{proto: "udp", addr: "127.0.0.53", port: 53, uid: 101, inode: 5353}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("udp rows = %+v\n     want %+v", got, want)
	}
}

// A line the reader cannot make sense of is not turned into a listener, and
// does not hide the lines around it.
func TestParseProcNetTableSkipsWhatItCannotRead(t *testing.T) {
	table := "header\n" +
		"   0: 0100007F:0277 00000000:0000 0A\n" + // short
		"   1: 0100007F 00000000:0000 0A 0:0 00:0 0 0 0 9 1\n" + // no port
		"   2: 0100007F:0277 00000000:0000 0A 0:0 00:0 0 root 0 9 1\n" + // uid is not a number
		"   3: 0100007F:0277 00000000:0000 0A 0:0 00:0 0 0 0 -9 1\n" + // inode is not a number
		"   4: 0100007F:0050 00000000:0000 0A 0:0 00:0 0 33 0 77 1\n" +
		"\n"
	got := parseProcNetTable(strings.NewReader(table), "tcp", procNetTCPListen)
	want := []procNetListener{{proto: "tcp", addr: "127.0.0.1", port: 80, uid: 33, inode: 77}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %+v, want %+v", got, want)
	}
	if rows := parseProcNetTable(strings.NewReader(""), "tcp", procNetTCPListen); len(rows) != 0 {
		t.Errorf("an empty table gave %+v", rows)
	}
}

// A table that is missing is skipped; a directory with none of them is
// reported as not read, which the census turns into a blind spot.
func TestProcNetListenersTellsNothingFromNotRead(t *testing.T) {
	dir := t.TempDir()
	if rows, read := procNetListeners(dir); read || len(rows) != 0 {
		t.Errorf("an empty directory: rows=%v read=%v, want none and not read", rows, read)
	}
	for name, body := range map[string]string{"tcp": procNetTCPFixture, "udp": procNetUDPFixture} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rows, read := procNetListeners(dir)
	if !read || len(rows) != 3 {
		t.Fatalf("rows=%+v read=%v, want the 2 tcp listeners and the 1 udp one", rows, read)
	}
	if rows[0].proto != "tcp" || rows[2].proto != "udp" {
		t.Errorf("rows are not in table order: %+v", rows)
	}
}
