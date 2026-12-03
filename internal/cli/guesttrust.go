package cli

import (
	"fmt"
	"net"
	"os"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The guest-binary trust rule (internal/daemon/guest_trust.go, docs/security-model.md) lives in
// the DAEMON: a daemon older than guestTrustMin probes and runs guest-side
// hauntty binaries — including a /tmp/hauntty any guest user could have
// planted — as root when it answers guest-list or an --via-agent census. A
// current client cannot change what an old daemon does, so it (a) never asks
// an old daemon for an --via-agent census (inventory, logs --vm), and (b)
// says so plainly wherever it asks one for guest-list.

// guestTrustMin is the first daemon release that applies the trust rule.
// Nothing a daemon below it sends says whether it applies the rule, so the
// version decides. Why the number is a development build's: stagedMinDaemon.
const guestTrustMin = "v0.11.0"

// daemonHasGuestTrust says whether a daemon of version ver applies the rule:
// the same build as this client, or a release at or above guestTrustMin. An
// unknown or unparseable version does not.
func daemonHasGuestTrust(ver string) bool {
	if ver == "" {
		return false
	}
	if ver == VersionString() || sameCommit(ver, VersionString()) {
		return true // this client's own code, which has the rule
	}
	v, ok := parseVersion(shortVersion(ver))
	if !ok {
		return false
	}
	min, _ := parseVersion(guestTrustMin)
	for i := 0; i < 3; i++ {
		if v[i] != min[i] {
			return v[i] > min[i]
		}
	}
	return true
}

// daemonVerLabel is a daemon version for a message.
func daemonVerLabel(ver string) string {
	if ver == "" {
		return "(version unknown)"
	}
	return shortVersion(ver)
}

// guestTrustWarning is the warning for a guest-list against a daemon that
// lacks the rule ("" when it has it).
func guestTrustWarning(ver, host string) string {
	if daemonHasGuestTrust(ver) {
		return ""
	}
	return fmt.Sprintf("daemon %s on %s probes guest binaries without the guest-binary trust rule; upgrade it (ends its sessions)", daemonVerLabel(ver), host)
}

// guestTrustBlindSpot is the inventory blind spot for an --via-agent census
// that was NOT delegated to a daemon lacking the rule.
func guestTrustBlindSpot(ver, reason string) string {
	return fmt.Sprintf("guests not censused over the agent: daemon %s lacks the guest-binary trust rule (upgrade the daemon, or fix staging: %s)", daemonVerLabel(ver), reason)
}

// sessionDaemonInfo asks the daemon behind conn for its version and the host
// of session sid (one list round trip on the connection already held).
func sessionDaemonInfo(conn net.Conn, sid string) (ver, host string) {
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetDeadline(time.Time{})
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
	if err != nil {
		return "", ""
	}
	for _, s := range resp.Sessions {
		if s.SID == sid || (sid == "" && s.Primary) {
			host = s.Host
		}
	}
	return resp.DaemonVersion, host
}

// printWarningsStderr is the text form of a result's warnings.
func printWarningsStderr(ws []string) {
	for _, w := range ws {
		fmt.Fprintln(os.Stderr, "hauntty: warning: "+shown(w))
	}
}
