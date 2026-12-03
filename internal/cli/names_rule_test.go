package cli

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/sshx"
)

// Package sshx repeats the session-name alphabet because it must not
// import the daemon. Everything the sshx rule accepts, the daemon accepts,
// except a SID-shaped name, which only the daemon needs to refuse.
func TestSessionNameRuleMatchesDaemon(t *testing.T) {
	names := []string{"a", "spectral-willow", "x1", "a-", "build", strings.Repeat("a", 32), strings.Repeat("a", 33),
		"", "1a", "-a", "A", "a_b", "a b", "a;b", "a$b", "é", "abcdef12", "deadbeef"}
	for _, n := range names {
		sshOK := sshx.CheckSessionName(n) == nil
		daemonOK := daemon.ValidateName(n) == nil
		sidShaped := looksLikeSIDRef(n)
		if sshOK != daemonOK && !(sshOK && sidShaped) {
			t.Errorf("name %q: ssh rule %v, daemon rule %v", n, sshOK, daemonOK)
		}
	}
}
