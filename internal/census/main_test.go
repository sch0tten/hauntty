package census

import (
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// TestMain keeps the suite off the machine it runs on: the socket directory
// and $HOME are private to this run (see package testenv).
func TestMain(m *testing.M) {
	testenv.Main(m, &protocol.SocketDir)
}
