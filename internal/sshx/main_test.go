package sshx

import (
	"os"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// TestMain keeps the suite off the machine it runs on: the socket directory
// and $HOME are private to this run (see package testenv), and the names
// `ssh` and `scp` resolve to a stand-in for the whole run (stubssh_test.go),
// so no test of this package can open a connection to a host.
//
// The stand-in is this test binary under another name; started that way it
// never reaches the tests.
func TestMain(m *testing.M) {
	if prog, ok := runningAsStub(); ok {
		testenv.Helper()
		os.Exit(stubMain(prog, os.Args[1:]))
	}
	testenv.Main(m, &protocol.SocketDir, installStubs)
}
