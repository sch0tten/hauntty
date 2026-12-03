package daemon

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The listening sockets of a machine, as /proc/net/{tcp,tcp6,udp,udp6} list
// them. This file is the one reader of those tables on a host; the shell
// probe selects the same rows with awk inside a guest ("$4 == st", columns
// 2, 8 and 10) and hands the address column to the same parseProcNetAddr, so
// the two tiers cannot describe one socket differently.
//
// A table is read as a stream and only its listening rows are kept: on a
// busy machine it has one line per socket.

// The state column of a listening TCP socket (TCP_LISTEN) and of a bound,
// unconnected UDP socket (TCP_CLOSE), as the kernel prints it.
const (
	procNetTCPListen = "0A"
	procNetUDPBound  = "07"
)

// procNetTables are the four tables, in the order the census lists them.
var procNetTables = []struct{ name, state string }{
	{"tcp", procNetTCPListen},
	{"tcp6", procNetTCPListen},
	{"udp", procNetUDPBound},
	{"udp6", procNetUDPBound},
}

// procNetListener is one listening row.
type procNetListener struct {
	proto string // the table's name: tcp, tcp6, udp, udp6
	addr  string
	port  int
	uid   int
	inode uint64
}

// procNetListeners reads the listening rows of every table under dir (the
// machine's /proc/net). A table that does not exist is skipped: a kernel
// without IPv6 has no tcp6. read reports whether at least one table could
// be opened, which is what tells "no listeners" from "could not look".
func procNetListeners(dir string) (rows []procNetListener, read bool) {
	for _, t := range procNetTables {
		f, err := os.Open(filepath.Join(dir, t.name))
		if err != nil {
			continue
		}
		read = true
		rows = append(rows, parseProcNetTable(f, t.name, t.state)...)
		f.Close()
	}
	return rows, read
}

// parseProcNetTable returns the rows of one table whose state column is
// state. The first line is the header. A row that is too short, or whose
// address, uid or inode does not parse, is skipped: the kernel writes this
// file, and a line this reader does not understand is not a listener it can
// describe.
func parseProcNetTable(r io.Reader, proto, state string) []procNetListener {
	var rows []procNetListener
	sc := bufio.NewScanner(r)
	sc.Scan() // header
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 10 || f[3] != state {
			continue
		}
		addr, port, ok := parseProcNetAddr(f[1])
		if !ok {
			continue
		}
		uid, err := strconv.Atoi(f[7])
		if err != nil {
			continue
		}
		inode, err := strconv.ParseUint(f[9], 10, 64)
		if err != nil {
			continue
		}
		rows = append(rows, procNetListener{proto: proto, addr: addr, port: port, uid: uid, inode: inode})
	}
	return rows
}
