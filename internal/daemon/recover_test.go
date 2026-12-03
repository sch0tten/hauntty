package daemon

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

func TestRecoverRequestKeepsTheDaemonAlive(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	survived := false
	func() {
		defer func() { survived = true }()
		defer recoverRequest()
		var lines []string
		_ = lines[len(lines)-1] // the kind of bug a bad request can reach
	}()
	if !survived {
		t.Fatal("the panic escaped")
	}
	if got := buf.String(); !strings.Contains(got, "BUG: panic while serving a request") || !strings.Contains(got, "index out of range") {
		t.Errorf("the panic was not logged with its cause: %q", got)
	}
}
